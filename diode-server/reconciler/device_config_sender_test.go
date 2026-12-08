package reconciler

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/netboxdiodeplugin"
)

type fakeDeliverer struct {
	mu       sync.Mutex
	requests []netboxdiodeplugin.DeviceConfigsRequest
	refused  int
	status   string
	err      error
	maxBody  int // a larger body is refused as too large; 0 is no limit
}

func (f *fakeDeliverer) DeliverDeviceConfigs(_ context.Context, req netboxdiodeplugin.DeviceConfigsRequest) (*netboxdiodeplugin.DeviceConfigsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	if f.err != nil {
		return nil, f.err
	}
	if f.maxBody > 0 {
		body, err := netboxdiodeplugin.EncodeDeviceConfigsRequest(req)
		if err != nil {
			return nil, err
		}
		if len(body) > f.maxBody {
			f.refused++
			return nil, netboxdiodeplugin.ErrDeviceConfigsTooLarge
		}
	}
	resp := &netboxdiodeplugin.DeviceConfigsResponse{}
	for _, e := range req.Entities {
		resp.Results = append(resp.Results, netboxdiodeplugin.DeviceConfigResult{ID: e.ID, Status: f.status})
	}
	return resp, nil
}

type fakeDeviceConfigMetrics struct {
	mu     sync.Mutex
	counts map[string]int64
}

func (m *fakeDeviceConfigMetrics) RecordDeviceConfigDelivery(_ context.Context, status string, count int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.counts == nil {
		m.counts = map[string]int64{}
	}
	m.counts[status] += count
}

func (m *fakeDeviceConfigMetrics) get(status string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.counts[status]
}

// configEntity carries a config of random bytes, which gzip cannot shrink, so
// size tests stay exact.
func configEntity(name string, size int) *diodepb.Entity {
	running := make([]byte, size)
	_, _ = rand.Read(running)
	return deviceEntity(name, &diodepb.DeviceConfig{Running: running})
}

// sentRunning decodes the running config of a sent entity: base64, then gzip.
func sentRunning(t *testing.T, entityJSON json.RawMessage) []byte {
	t.Helper()
	var got struct {
		Device struct {
			Config struct {
				Running string `json:"running"`
			} `json:"config"`
		} `json:"device"`
	}
	require.NoError(t, json.Unmarshal(entityJSON, &got))
	compressed, err := base64.StdEncoding.DecodeString(got.Device.Config.Running)
	require.NoError(t, err)
	r, err := gzip.NewReader(bytes.NewReader(compressed))
	require.NoError(t, err)
	out, err := io.ReadAll(r)
	require.NoError(t, err)
	return out
}

func newTestSender(client DeviceConfigDeliverer, metrics DeviceConfigMetrics, opts DeviceConfigSenderOptions) *DeviceConfigSender {
	return NewDeviceConfigSender(slog.New(slog.DiscardHandler), client, metrics, opts)
}

func defaultSenderOptions() DeviceConfigSenderOptions {
	return DeviceConfigSenderOptions{MaxQueueBytes: 1 << 20, MaxBatchBytes: 10_000, Cooldown: 10 * time.Minute}
}

// drain sends everything queued now, the way Run does, without a goroutine.
func drain(s *DeviceConfigSender) {
	for {
		select {
		case item := <-s.queue:
			s.queuedBytes.Add(-int64(len(item)))
			for next := json.RawMessage(item); next != nil; {
				var batch []json.RawMessage
				batch, next = s.collect(next)
				s.send(context.Background(), batch)
			}
		default:
			return
		}
	}
}

func TestDeviceConfigSenderDelivers(t *testing.T) {
	client := &fakeDeliverer{status: netboxdiodeplugin.DeviceConfigStatusStored}
	metrics := &fakeDeviceConfigMetrics{}
	s := newTestSender(client, metrics, defaultSenderOptions())

	s.Enqueue(context.Background(), configEntity("leaf1", 10))
	s.Enqueue(context.Background(), configEntity("leaf2", 10))
	drain(s)

	require.Len(t, client.requests, 1, "queued configs go in one request")
	require.Equal(t, netboxdiodeplugin.DeviceConfigEncodingGzip, client.requests[0].ConfigEncoding)
	require.Len(t, client.requests[0].Entities, 2)
	var got map[string]map[string]any
	require.NoError(t, json.Unmarshal(client.requests[0].Entities[0].EntityJSON, &got))
	require.Equal(t, "leaf1", got["device"]["name"])
	require.Equal(t, int64(2), metrics.get(netboxdiodeplugin.DeviceConfigStatusStored))
	require.Zero(t, s.queuedBytes.Load())
}

func TestDeviceConfigSenderSplitsBatchesByBytes(t *testing.T) {
	client := &fakeDeliverer{status: netboxdiodeplugin.DeviceConfigStatusStored}
	opts := defaultSenderOptions()
	opts.MaxBatchBytes = 3200
	s := newTestSender(client, &fakeDeviceConfigMetrics{}, opts)

	for _, name := range []string{"a", "b", "c"} {
		s.Enqueue(context.Background(), configEntity(name, 1000)) // ~1.4 KB of JSON each, random bytes do not compress
	}
	drain(s)

	require.Len(t, client.requests, 2)
	require.Len(t, client.requests[0].Entities, 2)
	require.Len(t, client.requests[1].Entities, 1)
	for _, req := range client.requests {
		require.LessOrEqual(t, requestBodySize(t, req), opts.MaxBatchBytes)
	}
	require.Zero(t, s.queuedBytes.Load())
}

func TestDeviceConfigSenderFullBatchBodyFitsTheLimit(t *testing.T) {
	client := &fakeDeliverer{status: netboxdiodeplugin.DeviceConfigStatusStored}
	opts := defaultSenderOptions()
	opts.MaxBatchBytes = 5000
	s := newTestSender(client, &fakeDeviceConfigMetrics{}, opts)

	// Small entities fill a batch to within one entity of the limit, so the
	// keys around each entity are most of what is not counted.
	for i := range 90 {
		s.Enqueue(context.Background(), configEntity(strconv.Itoa(i), 10))
	}
	drain(s)

	require.Greater(t, len(client.requests), 1)
	require.Greater(t, len(client.requests[0].Entities), 10)
	for _, req := range client.requests {
		require.LessOrEqual(t, requestBodySize(t, req), opts.MaxBatchBytes)
	}
}

func requestBodySize(t *testing.T, req netboxdiodeplugin.DeviceConfigsRequest) int {
	t.Helper()
	body, err := netboxdiodeplugin.EncodeDeviceConfigsRequest(req)
	require.NoError(t, err)
	return len(body)
}

func TestDeviceConfigSenderSplitsARefusedBatch(t *testing.T) {
	// The limit fits one entity, not two: as with a proxy limit below NetBox's.
	client := &fakeDeliverer{status: netboxdiodeplugin.DeviceConfigStatusStored, maxBody: 2000}
	metrics := &fakeDeviceConfigMetrics{}
	s := newTestSender(client, metrics, defaultSenderOptions())

	for _, name := range []string{"a", "b", "c", "d"} {
		s.Enqueue(context.Background(), configEntity(name, 1000))
	}
	drain(s)

	require.Equal(t, int64(4), metrics.get(netboxdiodeplugin.DeviceConfigStatusStored))
	require.Zero(t, metrics.get(DeviceConfigRequestTooLarge))
	require.Equal(t, 3, client.refused) // 4 entities, then 2 and 2

	// Later batches use the lowered bound: nothing more is refused.
	sent := len(client.requests)
	for _, name := range []string{"e", "f", "g", "h"} {
		s.Enqueue(context.Background(), configEntity(name, 1000))
	}
	drain(s)

	require.Equal(t, int64(8), metrics.get(netboxdiodeplugin.DeviceConfigStatusStored))
	require.Equal(t, 3, client.refused)
	require.Len(t, client.requests, sent+4)
}

func TestDeviceConfigSenderDropsAConfigRefusedAlone(t *testing.T) {
	client := &fakeDeliverer{status: netboxdiodeplugin.DeviceConfigStatusStored, maxBody: 1000}
	metrics := &fakeDeviceConfigMetrics{}
	s := newTestSender(client, metrics, defaultSenderOptions())

	s.Enqueue(context.Background(), configEntity("a", 1000))
	s.Enqueue(context.Background(), configEntity("b", 1000))
	drain(s)

	// The pair is refused, then "a" alone; "b" is as large, so it is not sent.
	require.Len(t, client.requests, 2)
	require.Equal(t, int64(2), metrics.get(DeviceConfigRequestTooLarge))
	require.Zero(t, metrics.get(netboxdiodeplugin.DeviceConfigStatusStored))

	// A refusal does not pause delivery: a smaller config is still sent.
	s.Enqueue(context.Background(), configEntity("c", 10))
	drain(s)
	require.Equal(t, int64(1), metrics.get(netboxdiodeplugin.DeviceConfigStatusStored))
}

func TestDeviceConfigSenderDrops(t *testing.T) {
	t.Run("a config larger than one batch", func(t *testing.T) {
		client := &fakeDeliverer{}
		metrics := &fakeDeviceConfigMetrics{}
		opts := defaultSenderOptions()
		opts.MaxBatchBytes = 100
		s := newTestSender(client, metrics, opts)

		s.Enqueue(context.Background(), configEntity("big", 1000))
		drain(s)

		require.Empty(t, client.requests)
		require.Equal(t, int64(1), metrics.get(DeviceConfigDroppedTooLarge))
	})

	t.Run("a full queue", func(t *testing.T) {
		client := &fakeDeliverer{status: netboxdiodeplugin.DeviceConfigStatusStored}
		metrics := &fakeDeviceConfigMetrics{}
		opts := defaultSenderOptions()
		opts.MaxQueueBytes = 2000
		s := newTestSender(client, metrics, opts)

		s.Enqueue(context.Background(), configEntity("a", 1000))
		s.Enqueue(context.Background(), configEntity("b", 1000))

		require.Equal(t, int64(1), metrics.get(DeviceConfigDroppedQueueFull))
		drain(s)
		require.Equal(t, int64(1), metrics.get(netboxdiodeplugin.DeviceConfigStatusStored))
	})
}

func TestDeviceConfigSenderPauses(t *testing.T) {
	tests := []struct {
		name       string
		client     *fakeDeliverer
		wantStatus string
	}{
		{name: "no config store", client: &fakeDeliverer{status: netboxdiodeplugin.DeviceConfigStatusNoHandler}, wantStatus: netboxdiodeplugin.DeviceConfigStatusNoHandler},
		{name: "older plugin", client: &fakeDeliverer{err: netboxdiodeplugin.ErrDeviceConfigsNotSupported}, wantStatus: DeviceConfigNotSupported},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metrics := &fakeDeviceConfigMetrics{}
			s := newTestSender(tt.client, metrics, defaultSenderOptions())
			now := time.Unix(1_800_000_000, 0)
			s.now = func() time.Time { return now }

			s.Enqueue(context.Background(), configEntity("leaf1", 10))
			drain(s)
			require.Equal(t, int64(1), metrics.get(tt.wantStatus))

			// Paused: nothing is queued or sent.
			s.Enqueue(context.Background(), configEntity("leaf1", 10))
			drain(s)
			require.Len(t, tt.client.requests, 1)
			require.Equal(t, int64(1), metrics.get(DeviceConfigDroppedPaused))

			// After the cool-down, sending starts again.
			now = now.Add(10*time.Minute + time.Second)
			s.Enqueue(context.Background(), configEntity("leaf1", 10))
			drain(s)
			require.Len(t, tt.client.requests, 2)
		})
	}
}

func TestDeviceConfigSenderFailuresDoNotPause(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantStatus string
	}{
		{name: "netbox down", err: errors.New("connection refused"), wantStatus: DeviceConfigRequestFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &fakeDeliverer{err: tt.err}
			metrics := &fakeDeviceConfigMetrics{}
			s := newTestSender(client, metrics, defaultSenderOptions())

			s.Enqueue(context.Background(), configEntity("leaf1", 10))
			drain(s)
			s.Enqueue(context.Background(), configEntity("leaf1", 10))
			drain(s)

			require.Len(t, client.requests, 2)
			require.Equal(t, int64(2), metrics.get(tt.wantStatus))
		})
	}
}

func TestDeviceConfigSenderRunStopsWithContext(t *testing.T) {
	client := &fakeDeliverer{status: netboxdiodeplugin.DeviceConfigStatusStored}
	metrics := &fakeDeviceConfigMetrics{}
	s := newTestSender(client, metrics, defaultSenderOptions())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Run(ctx)
	}()

	s.Enqueue(ctx, configEntity("leaf1", 10))
	require.Eventually(t, func() bool { return metrics.get(netboxdiodeplugin.DeviceConfigStatusStored) == 1 }, time.Second, 5*time.Millisecond)

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestDeviceConfigSenderRunSendsNothingOnAnEndedContext(t *testing.T) {
	client := &fakeDeliverer{status: netboxdiodeplugin.DeviceConfigStatusStored}
	opts := defaultSenderOptions()
	opts.MaxBatchBytes = 2000 // one entity for each batch, so Run always carries one
	s := newTestSender(client, &fakeDeviceConfigMetrics{}, opts)
	for _, name := range []string{"a", "b", "c"} {
		s.Enqueue(context.Background(), configEntity(name, 1000))
	}
	require.Len(t, s.queue, 3)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.Run(ctx)

	require.Empty(t, client.requests)
}

func TestDeviceConfigSenderCompresses(t *testing.T) {
	client := &fakeDeliverer{status: netboxdiodeplugin.DeviceConfigStatusStored}
	opts := defaultSenderOptions()
	opts.MaxBatchBytes = 100_000
	s := newTestSender(client, &fakeDeviceConfigMetrics{}, opts)

	// A 1 MB text config: without compression it would be dropped as too large.
	running := bytes.Repeat([]byte("interface Ethernet1\n description uplink\n!\n"), 25_000)
	s.Enqueue(context.Background(), deviceEntity("leaf1", &diodepb.DeviceConfig{Running: running}))
	drain(s)

	require.Len(t, client.requests, 1)
	sent := client.requests[0].Entities[0].EntityJSON
	require.Less(t, len(sent), 100_000)
	require.Equal(t, running, sentRunning(t, sent))
}

func TestDeviceConfigSenderEnqueueWithoutConfig(t *testing.T) {
	client := &fakeDeliverer{status: netboxdiodeplugin.DeviceConfigStatusSkipped}
	s := newTestSender(client, &fakeDeviceConfigMetrics{}, defaultSenderOptions())
	require.NotPanics(t, func() { s.Enqueue(context.Background(), deviceEntity("leaf1", nil)) })
}
