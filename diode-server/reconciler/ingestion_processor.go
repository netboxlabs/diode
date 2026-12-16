package reconciler

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/cloudflare/backoff"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/protobuf/proto"

	"github.com/netboxlabs/diode/diode-server/entityhash"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/gen/netbox"
	"github.com/netboxlabs/diode/diode-server/graph"
	"github.com/netboxlabs/diode/diode-server/netboxdiodeplugin"
	"github.com/netboxlabs/diode/diode-server/reconciler/ops"
	"github.com/netboxlabs/diode/diode-server/sentry"
	"github.com/netboxlabs/diode/diode-server/telemetry"
)

const (
	// DefaultRedisStreamID is the default redis stream id for ingestion
	DefaultRedisStreamID = "diode.v1.ingest-stream"

	// DefaultRedisConsumerGroup is the default redis consumer group for ingestion
	DefaultRedisConsumerGroup = "diode-reconciler"

	// RedisIngestEntityIndexName is the name of the redis index for ingest entities
	RedisIngestEntityIndexName = "ingest-entity"

	// RedisConsumerGroupExistsErrMsg is the error message returned by the redis client when the consumer group already exists
	RedisConsumerGroupExistsErrMsg = "BUSYGROUP Consumer Group name already exists"
)

// RedisClient is an interface that represents the methods used from redis.Client
type RedisClient interface {
	Ping(ctx context.Context) *redis.StatusCmd
	Close() error
	XGroupCreateMkStream(ctx context.Context, stream, group, start string) *redis.StatusCmd
	XReadGroup(ctx context.Context, a *redis.XReadGroupArgs) *redis.XStreamSliceCmd
	XAck(ctx context.Context, stream, group string, ids ...string) *redis.IntCmd
	XDel(ctx context.Context, stream string, ids ...string) *redis.IntCmd
	Do(ctx context.Context, args ...interface{}) *redis.Cmd
	Scan(ctx context.Context, cursor uint64, match string, count int64) *redis.ScanCmd
	Del(ctx context.Context, keys ...string) *redis.IntCmd
	Pipeline() redis.Pipeliner
}

// IngestionProcessor processes ingested data
type IngestionProcessor struct {
	Config             Config
	logger             *slog.Logger
	hostname           string
	redisClient        RedisClient
	redisStreamClient  RedisClient
	redisStreamID      string
	redisConsumerGroup string
	ops                IngestionProcessorOps
	metrics            Metrics
	graphService       *graph.Service   // nil when ENABLE_GRAPH_DB is false
	graphPruneInterval time.Duration    // 0 means graphHistoryPruneInterval
	deviceConfigs      DeviceConfigSink // nil drops device configs at intake

	// mx protects the lifecycle fields below, set by Start and read by
	// Stop/shutdown. They follow the IngestionLogProcessor lifecycle:
	// readCancel asks the loop to stop reading and finish the batch in hand,
	// workCancel aborts that batch, done closes when the loop has exited.
	mx         sync.Mutex
	readCancel context.CancelFunc
	workCancel context.CancelFunc
	done       chan struct{}
}

// IngestionProcessorOps represents the basic operations that the ingestion processor performs
type IngestionProcessorOps interface {
	CreateIngestionLog(ctx context.Context, ingestionLog *reconcilerpb.IngestionLog, sourceMetadata []byte) (*ops.CreateIngestionLogResult, error)
	BulkCreateIngestionLogs(ctx context.Context, ingestionLogs []*reconcilerpb.IngestionLog, sourceMetadata [][]byte, entityHashes []string) ([]*ops.CreateIngestionLogResult, error)
	BulkPlan(ctx context.Context, items []ops.QueuedIngestionLog, branchID string) []ops.BulkGenerateChangeSetResult
	BulkPlanApply(ctx context.Context, items []ops.QueuedIngestionLog, branchID string) []ops.BulkPlanApplyResult
	DefaultBranch(ctx context.Context) (*netboxdiodeplugin.Branch, error)
	RefreshDefaultBranch(ctx context.Context) (*netboxdiodeplugin.Branch, error)
	HasBranchLoaded() bool
}

// ProcessorOption is a functional option for configuring IngestionProcessor
type ProcessorOption func(*IngestionProcessor)

// WithGraphService sets the graph.Service for graph-based entity extraction.
// When set, entities are also stored in the graph database for relationship tracking.
// Pass nil to disable graph extraction.
func WithGraphService(svc *graph.Service) ProcessorOption {
	return func(p *IngestionProcessor) {
		p.graphService = svc
	}
}

// WithDeviceConfigSink hands the device configs that entities carry to sink.
// Without it, device configs are removed at intake and dropped.
func WithDeviceConfigSink(sink DeviceConfigSink) ProcessorOption {
	return func(p *IngestionProcessor) {
		p.deviceConfigs = sink
	}
}

// NewIngestionProcessor creates a new ingestion processor
func NewIngestionProcessor(_ context.Context, logger *slog.Logger, cfg Config, redisClient, redisStreamClient RedisClient, redisStreamID string, redisConsumerGroup string, ops IngestionProcessorOps, metrics Metrics, opts ...ProcessorOption) (*IngestionProcessor, error) {
	hostname, err := os.Hostname()
	if err != nil {
		return nil, fmt.Errorf("failed to get hostname: %v", err)
	}

	component := &IngestionProcessor{
		Config:             cfg,
		logger:             logger,
		hostname:           hostname,
		redisClient:        redisClient,
		redisStreamClient:  redisStreamClient,
		redisStreamID:      redisStreamID,
		redisConsumerGroup: redisConsumerGroup,
		ops:                ops,
		metrics:            metrics,
	}

	// Apply functional options
	for _, opt := range opts {
		opt(component)
	}

	return component, nil
}

// Name returns the name of the component
func (p *IngestionProcessor) Name() string {
	return "reconciler-ingestion-processor"
}

// Start starts the component. Stop or cancelling ctx makes it stop reading
// and finish the batch in hand, so a stopped pod leaves no entry pending with
// a consumer that no pod uses again.
func (p *IngestionProcessor) Start(ctx context.Context) error {
	p.logger.Info("starting component", "name", p.Name())

	workCtx, workCancel := context.WithCancel(context.WithoutCancel(ctx))
	readCtx, readCancel := context.WithCancel(workCtx)
	done := make(chan struct{})

	p.mx.Lock()
	p.readCancel = readCancel
	p.workCancel = workCancel
	p.done = done
	p.mx.Unlock()

	var watchWG sync.WaitGroup
	watchWG.Add(1)
	go func() {
		defer watchWG.Done()
		select {
		case <-ctx.Done():
			p.shutdown()
		case <-done:
		}
	}()

	err := p.run(readCtx, workCtx)
	workCancel()
	close(done)
	watchWG.Wait()
	return err
}

func (p *IngestionProcessor) run(readCtx, workCtx context.Context) error {
	if p.graphService != nil && p.Config.GraphSnapshotHistoryRetentionDays > 0 {
		// Stop the pruning before Start returns: callers may release the
		// database pool as soon as it does.
		pruneCtx, stopPrune := context.WithCancel(readCtx)
		pruneDone := make(chan struct{})
		go func() {
			defer close(pruneDone)
			p.pruneGraphHistory(pruneCtx)
		}()
		defer func() {
			stopPrune()
			<-pruneDone
		}()
	}
	return p.consumeIngestionStream(readCtx, workCtx, p.redisStreamID, p.redisConsumerGroup, fmt.Sprintf("%s-%s", p.redisConsumerGroup, p.hostname))
}

// Stop stops the component. It waits for the batch in hand to finish, up to
// defaultProcessorGracefulShutdownTimeout, before it closes the Redis clients.
func (p *IngestionProcessor) Stop() error {
	p.logger.Info("stopping component", "name", p.Name())
	p.shutdown()
	redisClientErr := p.redisClient.Close()
	redisStreamErr := p.redisStreamClient.Close()

	return errors.Join(redisStreamErr, redisClientErr)
}

// ingestStreamReadBlock bounds how long a read waits for new entries. The
// client does not end a blocking read when its ctx is cancelled, so this is
// how long an idle processor takes to notice a stop.
const ingestStreamReadBlock = time.Second

// shutdown asks the consume loop to finish the batch in hand and waits for it.
// A batch still running after defaultProcessorGracefulShutdownTimeout is
// aborted: its unhandled entries stay pending.
func (p *IngestionProcessor) shutdown() {
	p.mx.Lock()
	readCancel, workCancel, done := p.readCancel, p.workCancel, p.done
	p.mx.Unlock()

	if readCancel == nil || done == nil {
		return
	}
	readCancel()

	select {
	case <-done:
	case <-time.After(defaultProcessorGracefulShutdownTimeout):
		p.logger.Warn("ingestion processor did not finish its batch within timeout, forcing cancel",
			"name", p.Name(), "timeout", defaultProcessorGracefulShutdownTimeout)
		workCancel()
		<-done
	}
}

// consumeIngestionStream reads with ctx and handles entries with workCtx:
// cancelling ctx stops the reads but lets the batch in hand finish.
func (p *IngestionProcessor) consumeIngestionStream(ctx, workCtx context.Context, redisStreamID string, redisConsumerGroup, redisConsumer string) error {
	err := p.redisStreamClient.XGroupCreateMkStream(ctx, redisStreamID, redisConsumerGroup, "$").Err()
	if err != nil && err.Error() != RedisConsumerGroupExistsErrMsg {
		return err
	}

	b := backoff.New(10*time.Second, time.Second)
	for {
		select {
		case <-ctx.Done():
			p.logger.Debug("ingestion processor exiting consumer loop on request")
			return nil
		default:
		}
		streams, err := p.redisStreamClient.XReadGroup(ctx, &redis.XReadGroupArgs{
			Group:    redisConsumerGroup,
			Consumer: redisConsumer,
			Streams:  []string{redisStreamID, ">"},
			Count:    100,
			Block:    ingestStreamReadBlock,
		}).Result()
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil || len(streams) == 0 {
			if strings.Contains(err.Error(), "NOGROUP") {
				err := p.redisStreamClient.XGroupCreateMkStream(ctx, redisStreamID, redisConsumerGroup, "$").Err()
				if err != nil && err.Error() != RedisConsumerGroupExistsErrMsg {
					p.logger.Debug("Failed to recreate Redis consumer group.")
				}
			}
			select {
			case <-ctx.Done():
				p.logger.Debug("ingestion processor exiting consumer loop on request")
				return nil
			case <-time.After(b.Duration()):
				continue
			}
		}
		b.Reset()

		if stop, err := p.handleBatch(workCtx, streams[0].Messages, redisConsumer); stop {
			return err
		}
	}
}

// handleBatch handles the entries of one read in order. It reports stop when
// the consume loop must end: an entry failed, or workCtx was cancelled and
// the entries not yet handled stay pending.
func (p *IngestionProcessor) handleBatch(workCtx context.Context, msgs []redis.XMessage, redisConsumer string) (stop bool, err error) {
	for _, msg := range msgs {
		if workCtx.Err() != nil {
			p.logger.Warn("ingestion processor aborted its batch, the rest stays pending")
			return true, nil
		}
		if err := p.handleStreamMessage(workCtx, msg); err != nil {
			p.logger.Error("failed to handle stream message", "error", err, "message", msg)

			contextMap := map[string]any{
				"redis_stream_msg_id": msg.ID,
				"consumer":            redisConsumer,
				"hostname":            p.hostname,
			}
			sentry.CaptureError(fmt.Errorf("failed to handle stream message: %v", err), nil, "Ingestion stream", contextMap)

			return true, err
		}
	}
	return false, nil
}

func (p *IngestionProcessor) handleStreamMessage(ctx context.Context, msg redis.XMessage) (err error) {
	ctx, span := telemetry.StartSpan(ctx, telemetry.SpanIngestionHandleStreamMessage,
		attribute.String(telemetry.AttributeHostname, p.hostname),
	)
	defer func() { telemetry.End(span, err) }()

	attrs := []attribute.KeyValue{
		attribute.String(telemetry.AttributeHostname, p.hostname),
	}
	ctx = telemetry.ContextWithMetricAttributes(ctx, attrs...)

	reqBytes := []byte(msg.Values["request"].(string))
	if enc, ok := msg.Values["encoding"].(string); ok && enc == "br" {
		var err error
		reqBytes, err = decompressBrotli(reqBytes)
		if err != nil {
			p.metrics.RecordHandleMessage(ctx, false)
			return fmt.Errorf("decompressing request: %w", err)
		}
	}

	ingestReq := &diodepb.IngestRequest{}
	if err := proto.Unmarshal(reqBytes, ingestReq); err != nil {
		p.metrics.RecordHandleMessage(ctx, false)
		return err
	}

	attrs = append(attrs,
		attribute.String(telemetry.AttributeSDKName, ingestReq.SdkName),
		attribute.String(telemetry.AttributeSDKVersion, ingestReq.SdkVersion),
		attribute.String(telemetry.AttributeProducerAppName, ingestReq.ProducerAppName),
		attribute.String(telemetry.AttributeProducerAppVersion, ingestReq.ProducerAppVersion),
	)
	ctx = telemetry.ContextWithMetricAttributes(ctx, attrs...)

	errs := make([]error, 0)

	ingestionTs, err := strconv.Atoi(msg.Values["ingestion_ts"].(string))
	if err != nil {
		errs = append(errs, fmt.Errorf("failed to convert ingestion timestamp: %v", err))
	} else {
		streamLag := int64(time.Since(time.Unix(0, int64(ingestionTs))).Seconds())
		span.SetAttributes(attribute.Int64(telemetry.AttributeStreamLag, streamLag))
	}

	span.SetAttributes(
		attribute.String(telemetry.AttributeRequestID, ingestReq.GetId()),
		attribute.Int(telemetry.AttributeEntityCount, len(ingestReq.GetEntities())),
	)

	// Not the request itself: entities can carry device configs, which hold
	// credentials and are removed only in CreateIngestionLogs.
	p.logger.Debug("handling ingest request", "request_id", ingestReq.GetId(), "entities", len(ingestReq.GetEntities()))

	createIngestionLogsErrs := p.CreateIngestionLogs(ctx, ingestReq, ingestionTs)
	if len(createIngestionLogsErrs) > 0 {
		errs = append(errs, createIngestionLogsErrs...)
	}

	// Ack and delete regardless of outcome. Acknowledged entries are never
	// re-read (the consume loop only asks for undelivered entries), so keeping
	// a failed one serves no purpose, while it still counts toward XLEN. Enough
	// of them would trip the stream-length backpressure gate permanently and
	// stall the database processors with nothing left to drain.
	//
	// The client already retries transient command failures. Anything that
	// still fails is logged rather than swallowed: an entry left behind here
	// is invisible otherwise, and it keeps counting toward the gate.
	if err := p.redisStreamClient.XAck(ctx, p.redisStreamID, p.redisConsumerGroup, msg.ID).Err(); err != nil {
		p.logger.Warn("failed to ack stream entry", "error", err, "redis_stream_msg_id", msg.ID)
	}
	if err := p.redisStreamClient.XDel(ctx, p.redisStreamID, msg.ID).Err(); err != nil {
		p.logger.Warn("failed to delete stream entry, it stays counted toward the backpressure threshold",
			"error", err, "redis_stream_msg_id", msg.ID)
	}

	if len(errs) > 0 {
		errsStr := make([]string, 0)
		for _, err := range errs {
			errsStr = append(errsStr, err.Error())
		}
		p.logger.Warn("failed to handle ingest request", slog.String("request_id", ingestReq.Id), slog.Any("errors", errsStr))

		contextMap := map[string]any{
			"redis_stream_msg_id": msg.ID,
			"consumer":            fmt.Sprintf("%s-%s", p.redisConsumerGroup, p.hostname),
			"hostname":            p.hostname,
		}
		sentry.CaptureError(fmt.Errorf("failed to handle ingest request: %v", errs), nil, "Ingestion request", contextMap)
		p.metrics.RecordHandleMessage(ctx, false)
	} else {
		p.metrics.RecordHandleMessage(ctx, true)
	}

	return nil
}

// CreateIngestionLogs creates ingestion logs for an ingest request using bulk operations
func (p *IngestionProcessor) CreateIngestionLogs(ctx context.Context, ingestReq *diodepb.IngestRequest, ingestionTs int) (errs []error) {
	ctx, span := telemetry.StartSpan(ctx, telemetry.SpanIngestionCreateIngestionLogs,
		attribute.String(telemetry.AttributeRequestID, ingestReq.GetId()),
		attribute.Int(telemetry.AttributeEntityCount, len(ingestReq.GetEntities())),
	)
	defer func() {
		if len(errs) > 0 {
			telemetry.End(span, errors.Join(errs...))
		} else {
			telemetry.End(span, nil)
		}
	}()

	errs = make([]error, 0)

	// Resolve the default branch via the 60s LRU cache. A short staleness
	// window on a value that changes rarely is acceptable, and avoids a
	// per-batch NetBox hit that thrashes plugin workers under burst ingest.
	_, _ = p.ops.DefaultBranch(ctx)

	// Phase 1: Pre-validate entities, build ingestion log protos, and generate entity hashes
	fingerprinter := entityhash.NewEntityFingerprinter()

	type validEntity struct {
		index        int
		ingestionLog *reconcilerpb.IngestionLog
		entityHash   string
		entity       *diodepb.Entity
		objectType   string
	}

	var valid []validEntity

	for i, v := range ingestReq.GetEntities() {
		if v.GetEntity() == nil {
			errs = append(errs, fmt.Errorf("entity at index %d is nil", i))
			continue
		}
		if v.GetDeviceConfig() != nil {
			// It names no device, so it can be neither reconciled nor delivered.
			errs = append(errs, fmt.Errorf("entity at index %d: a device_config entity names no device; send the config in Device.config", i))
			continue
		}

		objectType, err := netbox.GetObjectType(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to extract object type for index %d: %v", i, err))
			continue
		}

		// A device config is not reconciled: it leaves the entity before the
		// hash, the ingestion log and the graph, and goes to the sink once the
		// entity passes validation and hashing.
		delivery := takeDeviceConfig(v)

		hash, err := fingerprinter.GenerateEntityHash(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to generate entity hash for index %d: %v", i, err))
			continue
		}

		if delivery != nil && p.deviceConfigs != nil {
			p.deviceConfigs.Enqueue(ctx, delivery)
		}

		ingestionLog := &reconcilerpb.IngestionLog{
			Id:                 uuid.NewString(),
			RequestId:          ingestReq.GetId(),
			ProducerAppName:    ingestReq.GetProducerAppName(),
			ProducerAppVersion: ingestReq.GetProducerAppVersion(),
			SdkName:            ingestReq.GetSdkName(),
			SdkVersion:         ingestReq.GetSdkVersion(),
			DataType:           objectType, // backwards compatibility
			ObjectType:         objectType,
			Entity:             v,
			IngestionTs:        int64(ingestionTs),
			State:              reconcilerpb.State_QUEUED,
			SourceTs:           v.GetTimestamp().AsTime().UnixNano(),
		}

		valid = append(valid, validEntity{
			index:        i,
			ingestionLog: ingestionLog,
			entityHash:   hash,
			entity:       v,
			objectType:   objectType,
		})
	}

	if len(valid) == 0 {
		return errs
	}

	// Phase 2-4: Bulk create via Ops
	logs := make([]*reconcilerpb.IngestionLog, len(valid))
	sourceMetadata := make([][]byte, len(valid))
	entityHashes := make([]string, len(valid))
	for i, v := range valid {
		logs[i] = v.ingestionLog
		sourceMetadata[i] = nil
		entityHashes[i] = v.entityHash
	}

	results, err := p.ops.BulkCreateIngestionLogs(ctx, logs, sourceMetadata, entityHashes)
	if err != nil {
		errs = append(errs, fmt.Errorf("failed to bulk create ingestion logs: %v", err))
		p.metrics.RecordIngestionLogCreate(ctx, false)
		return errs
	}

	// Entities of one request often share nested entities; a graph request
	// processes each shared entity once.
	var graphReq *graph.Request
	if p.graphService != nil {
		// Pass request-level metadata (e.g. run_id) for graph storage
		var reqMeta map[string]any
		if md := ingestReq.GetMetadata(); md != nil {
			reqMeta = md.AsMap()
		}
		graphReq = p.graphService.NewRequest(reqMeta)
	}

	// Phase 5: Post-processing — metrics, graph upserts, send to channel
	for i, result := range results {
		if result == nil {
			continue
		}

		v := valid[i]
		ingestionLog := result.IngestionLog
		id := result.ID

		if !result.WasDuplicate {
			p.logger.Debug("created new ingestion log", "id", id, "externalID", ingestionLog.GetId())
		} else {
			p.logger.Debug("ingested duplicate ingestion log", "id", id, "externalID", ingestionLog.GetId())
		}

		if result.Requeued {
			p.logger.Debug("requeued duplicate ingestion log for re-plan", "id", id, "externalID", ingestionLog.GetId())
			p.metrics.RecordIngestionLogRequeue(ctx)
		}

		attrs := []attribute.KeyValue{
			attribute.Bool(telemetry.AttributeDuplicate, result.WasDuplicate),
		}
		metricsCtx := telemetry.ContextWithMetricAttributes(ctx, attrs...)
		p.metrics.RecordIngestionLogCreate(metricsCtx, true)

		// Upsert entity into graph if graph DB is enabled (non-blocking, errors logged but not fatal)
		if graphReq != nil {
			start := time.Now()
			_, graphErr := graphReq.UpsertEntity(ctx, v.entity)
			duration := time.Since(start).Seconds()
			if graphErr != nil {
				p.logger.Warn("graph upsert entity failed",
					"error", graphErr,
					"ingestion_log_id", id,
					"entity_type", v.objectType)
				p.metrics.RecordGraphUpsert(ctx, false, v.objectType, duration)
			} else {
				p.metrics.RecordGraphUpsert(ctx, true, v.objectType, duration)
			}
		}

		if result.WasDuplicate && result.IngestionLog.State == reconcilerpb.State_IGNORED {
			p.logger.Debug("skipping ingestion log because it is a duplicate of an ignored ingestion log", "id", id, "externalID", ingestionLog.GetId())
		}
	}

	return errs
}

// graphHistoryPruneInterval is how often the processor prunes graph snapshot history.
const graphHistoryPruneInterval = 5 * time.Minute

// pruneGraphHistory deletes graph snapshot history older than the configured
// retention every graphHistoryPruneInterval, until ctx ends. Every pod runs
// it; the prune lock lets one of them work at a time.
func (p *IngestionProcessor) pruneGraphHistory(ctx context.Context) {
	retention := time.Duration(p.Config.GraphSnapshotHistoryRetentionDays) * 24 * time.Hour
	ticker := time.NewTicker(cmp.Or(p.graphPruneInterval, graphHistoryPruneInterval))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		result, err := p.graphService.PruneSnapshotHistory(ctx, retention)
		if err != nil {
			if ctx.Err() == nil {
				p.logger.Warn("graph snapshot history prune failed", "error", err)
			}
			continue
		}
		if result.SightingsDeleted > 0 || result.MetadataEmptied {
			p.logger.Info("pruned graph snapshot history",
				"sightings_deleted", result.SightingsDeleted,
				"snapshot_metadata_emptied", result.MetadataEmptied)
		}
	}
}

func decompressBrotli(data []byte) ([]byte, error) {
	r := brotli.NewReader(bytes.NewReader(data))
	out, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("brotli decompress: %w", err)
	}
	return out, nil
}
