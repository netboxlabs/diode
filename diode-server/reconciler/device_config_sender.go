package reconciler

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/gen/netbox"
	"github.com/netboxlabs/diode/diode-server/netboxdiodeplugin"
)

// Device config delivery outcomes recorded besides the plugin's own statuses
// (netboxdiodeplugin.DeviceConfigStatus*).
const (
	DeviceConfigDroppedQueueFull = "dropped_queue_full"
	DeviceConfigDroppedTooLarge  = "dropped_too_large"
	DeviceConfigDroppedPaused    = "dropped_paused"
	DeviceConfigRequestTooLarge  = "request_too_large"
	DeviceConfigNotSupported     = "not_supported"
	DeviceConfigRequestFailed    = "request_failed"
	DeviceConfigNoResult         = "no_result"
)

const (
	defaultDeviceConfigQueueBytes = 64 << 20
	defaultDeviceConfigBatchBytes = 2_000_000
	defaultDeviceConfigCooldown   = 10 * time.Minute

	deviceConfigQueueLength     = 1024
	deviceConfigMaxBatchEntries = 100
	deviceConfigRequestTimeout  = 30 * time.Second

	// The request body is the entities' JSON plus the keys around each entity
	// ({"id":..,"object_type":..,"entity":..}) and around the list. Batches
	// count both, so a full batch stays under MaxBatchBytes.
	deviceConfigEntityOverhead  = 64
	deviceConfigRequestOverhead = 64
)

// DeviceConfigDeliverer sends device configs to the NetBox Diode plugin.
type DeviceConfigDeliverer interface {
	DeliverDeviceConfigs(ctx context.Context, payload netboxdiodeplugin.DeviceConfigsRequest) (*netboxdiodeplugin.DeviceConfigsResponse, error)
}

// DeviceConfigMetrics records device config delivery outcomes.
type DeviceConfigMetrics interface {
	RecordDeviceConfigDelivery(ctx context.Context, status string, count int64)
}

// DeviceConfigSenderOptions configures a DeviceConfigSender.
type DeviceConfigSenderOptions struct {
	// MaxQueueBytes bounds the memory that configs waiting to be sent use.
	MaxQueueBytes int64
	// MaxBatchBytes bounds one request body. Keep it under NetBox's
	// DATA_UPLOAD_MAX_MEMORY_SIZE (2.5 MB by default). A config larger than
	// this is never sent. When NetBox, or a proxy in front of it, refuses a
	// body as too large, the sender splits the batch and lowers its own bound
	// to below that body's size until it restarts.
	MaxBatchBytes int
	// Cooldown is how long sending stops after the plugin reports that it has
	// no config store or no device-configs endpoint.
	Cooldown time.Duration
}

// DeviceConfigSender delivers device configs to NetBox, best effort.
//
// Enqueue never blocks the ingestion path: a config that does not fit in the
// queue is dropped and counted. Each discovery run sends the config again, so
// a dropped config only delays the next revision by one run. Nothing is
// stored and nothing is retried.
type DeviceConfigSender struct {
	logger      *slog.Logger
	client      DeviceConfigDeliverer
	metrics     DeviceConfigMetrics
	opts        DeviceConfigSenderOptions
	queue       chan json.RawMessage
	queuedBytes atomic.Int64
	batchBytes  int          // the bound collect uses; only Run's goroutine uses it
	pausedUntil atomic.Int64 // unix nanoseconds
	now         func() time.Time
}

// NewDeviceConfigSender creates a DeviceConfigSender. Call Run to send. Zero
// options take their defaults: 64 MiB queue, 2 MB batches, 10 minute cool-down.
func NewDeviceConfigSender(logger *slog.Logger, client DeviceConfigDeliverer, metrics DeviceConfigMetrics, opts DeviceConfigSenderOptions) *DeviceConfigSender {
	if opts.MaxQueueBytes <= 0 {
		opts.MaxQueueBytes = defaultDeviceConfigQueueBytes
	}
	if opts.MaxBatchBytes <= 0 {
		opts.MaxBatchBytes = defaultDeviceConfigBatchBytes
	}
	if opts.Cooldown <= 0 {
		opts.Cooldown = defaultDeviceConfigCooldown
	}
	return &DeviceConfigSender{
		logger:     logger,
		client:     client,
		metrics:    metrics,
		opts:       opts,
		queue:      make(chan json.RawMessage, deviceConfigQueueLength),
		batchBytes: opts.MaxBatchBytes,
		now:        time.Now,
	}
}

// Enqueue queues a device entity, config included, to send. It never blocks.
// The config blobs are gzip-compressed in place: configs compress well, which
// keeps large ones under NetBox's request body limit and the queue small.
func (s *DeviceConfigSender) Enqueue(ctx context.Context, entity *diodepb.Entity) {
	if s.paused() {
		s.record(ctx, DeviceConfigDroppedPaused, 1)
		return
	}
	if err := gzipDeviceConfig(entity.GetDevice().GetConfig()); err != nil {
		s.logger.Warn("failed to compress device config", "error", err)
		s.record(ctx, DeviceConfigRequestFailed, 1)
		return
	}
	data, err := netboxdiodeplugin.MarshalEntity(entity)
	if err != nil {
		s.logger.Warn("failed to encode device config", "error", err)
		s.record(ctx, DeviceConfigRequestFailed, 1)
		return
	}
	size := int64(len(data))
	if deviceConfigRequestOverhead+size+deviceConfigEntityOverhead > int64(s.opts.MaxBatchBytes) {
		s.record(ctx, DeviceConfigDroppedTooLarge, 1)
		return
	}
	if s.queuedBytes.Add(size) > s.opts.MaxQueueBytes {
		s.queuedBytes.Add(-size)
		s.record(ctx, DeviceConfigDroppedQueueFull, 1)
		return
	}
	select {
	case s.queue <- data:
	default:
		s.queuedBytes.Add(-size)
		s.record(ctx, DeviceConfigDroppedQueueFull, 1)
	}
}

// Run sends queued configs in batches until ctx ends.
func (s *DeviceConfigSender) Run(ctx context.Context) {
	var next json.RawMessage
	for {
		// A carried item skips the select below; stop here so that no batch
		// is sent on an ended context.
		if ctx.Err() != nil {
			return
		}
		if next == nil {
			select {
			case <-ctx.Done():
				return
			case item := <-s.queue:
				s.queuedBytes.Add(-int64(len(item)))
				next = item
			}
		}
		var batch []json.RawMessage
		batch, next = s.collect(next)
		s.send(ctx, batch)
	}
}

// collect builds one batch from first, already taken from the queue, and
// whatever else is queued now. It returns the item that did not fit, if any,
// for the next batch. An item's bytes leave queuedBytes when it leaves the
// queue.
func (s *DeviceConfigSender) collect(first json.RawMessage) (batch []json.RawMessage, carry json.RawMessage) {
	batch = []json.RawMessage{first}
	size := batchSize(batch)
	for len(batch) < deviceConfigMaxBatchEntries {
		select {
		case item := <-s.queue:
			s.queuedBytes.Add(-int64(len(item)))
			itemSize := len(item) + deviceConfigEntityOverhead
			if size+itemSize > s.batchBytes {
				return batch, item
			}
			batch = append(batch, item)
			size += itemSize
		default:
			return batch, nil
		}
	}
	return batch, nil
}

func (s *DeviceConfigSender) send(ctx context.Context, batch []json.RawMessage) {
	if s.paused() {
		s.record(ctx, DeviceConfigDroppedPaused, int64(len(batch)))
		return
	}
	if len(batch) == 1 && batchSize(batch) > s.batchBytes {
		// Larger than a body that was already refused as too large.
		s.record(ctx, DeviceConfigRequestTooLarge, 1)
		return
	}

	entities := make([]netboxdiodeplugin.BulkPlanEntity, len(batch))
	for i, item := range batch {
		entities[i] = netboxdiodeplugin.BulkPlanEntity{
			ID:         strconv.Itoa(i),
			ObjectType: netbox.DeviceObjectType,
			EntityJSON: item,
		}
	}

	reqCtx, cancel := context.WithTimeout(ctx, deviceConfigRequestTimeout)
	defer cancel()
	resp, err := s.client.DeliverDeviceConfigs(reqCtx, netboxdiodeplugin.DeviceConfigsRequest{
		Entities:       entities,
		ConfigEncoding: netboxdiodeplugin.DeviceConfigEncodingGzip,
	})
	count := int64(len(batch))
	switch {
	case errors.Is(err, netboxdiodeplugin.ErrDeviceConfigsNotSupported):
		s.record(ctx, DeviceConfigNotSupported, count)
		s.pause("the netbox diode plugin has no device-configs endpoint")
		return
	case errors.Is(err, netboxdiodeplugin.ErrDeviceConfigsTooLarge):
		s.tooLarge(ctx, batch)
		return
	case err != nil:
		s.logger.Warn("failed to deliver device configs", "error", err, "entities", count)
		s.record(ctx, DeviceConfigRequestFailed, count)
		return
	}

	byStatus := make(map[string]int64)
	for _, r := range resp.Results {
		byStatus[r.Status]++
		if r.Status == netboxdiodeplugin.DeviceConfigStatusError {
			s.logger.Warn("netbox failed to store a device config", "device_id", r.DeviceID, "detail", r.Detail)
		}
	}
	if missing := count - int64(len(resp.Results)); missing > 0 {
		byStatus[DeviceConfigNoResult] += missing
	}
	for status, n := range byStatus {
		s.record(ctx, status, n)
	}
	if byStatus[netboxdiodeplugin.DeviceConfigStatusNoHandler] > 0 {
		s.pause("netbox has no config store installed")
	}
}

// tooLarge handles a batch that NetBox, or a proxy in front of it, refused as
// too large: the bound drops below the refused size, so later batches fit, and
// the batch is sent again in halves. A single config is dropped.
func (s *DeviceConfigSender) tooLarge(ctx context.Context, batch []json.RawMessage) {
	if size := batchSize(batch); size <= s.batchBytes {
		s.batchBytes = size - 1
		s.logger.Warn("netbox refused a device config request as too large; lowering the batch size",
			"refused_bytes", size, "batch_bytes", s.batchBytes)
	}
	if len(batch) == 1 {
		s.record(ctx, DeviceConfigRequestTooLarge, 1)
		return
	}
	mid := len(batch) / 2
	s.send(ctx, batch[:mid])
	s.send(ctx, batch[mid:])
}

// batchSize is the size of the request body that carries batch.
func batchSize(batch []json.RawMessage) int {
	size := deviceConfigRequestOverhead
	for _, item := range batch {
		size += len(item) + deviceConfigEntityOverhead
	}
	return size
}

func (s *DeviceConfigSender) paused() bool {
	return s.now().UnixNano() < s.pausedUntil.Load()
}

func (s *DeviceConfigSender) pause(reason string) {
	until := s.now().Add(s.opts.Cooldown)
	s.pausedUntil.Store(until.UnixNano())
	s.logger.Info("device config delivery paused", "reason", reason, "until", until)
}

func (s *DeviceConfigSender) record(ctx context.Context, status string, count int64) {
	if s.metrics != nil {
		s.metrics.RecordDeviceConfigDelivery(ctx, status, count)
	}
}

// gzipDeviceConfig compresses each config blob in place.
func gzipDeviceConfig(config *diodepb.DeviceConfig) error {
	if config == nil {
		return nil
	}
	for _, blob := range []*[]byte{&config.Running, &config.Startup, &config.Candidate} {
		if len(*blob) == 0 {
			continue
		}
		var buf bytes.Buffer
		w, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		if err != nil {
			return err
		}
		if _, err := w.Write(*blob); err != nil {
			return err
		}
		if err := w.Close(); err != nil {
			return err
		}
		*blob = buf.Bytes()
	}
	return nil
}
