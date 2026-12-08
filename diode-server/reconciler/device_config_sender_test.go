package reconciler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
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
	status   string
	err      error
}

func (f *fakeDeliverer) DeliverDeviceConfigs(_ context.Context, req netboxdiodeplugin.DeviceConfigsRequest) (*netboxdiodeplugin.DeviceConfigsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	if f.err != nil {
		return nil, f.err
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

func configEntity(name string, size int) *diodepb.Entity {
	return deviceEntity(name, &diodepb.DeviceConfig{Running: []byte(strings.Repeat("x", size))})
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
	opts.MaxBatchBytes = 3000
	s := newTestSender(client, &fakeDeviceConfigMetrics{}, opts)

	for _, name := range []string{"a", "b", "c"} {
		s.Enqueue(context.Background(), configEntity(name, 1000)) // ~1.4 KB of JSON each
	}
	drain(s)

	require.Len(t, client.requests, 2)
	require.Len(t, client.requests[0].Entities, 2)
	require.Len(t, client.requests[1].Entities, 1)
	for _, req := range client.requests {
		size := 0
		for _, e := range req.Entities {
			size += len(e.EntityJSON)
		}
		require.LessOrEqual(t, size, opts.MaxBatchBytes)
	}
	require.Zero(t, s.queuedBytes.Load())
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
		{name: "too large", err: netboxdiodeplugin.ErrDeviceConfigsTooLarge, wantStatus: DeviceConfigRequestTooLarge},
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
