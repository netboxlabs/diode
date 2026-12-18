package reconciler

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/graph"
	gm "github.com/netboxlabs/diode/diode-server/graph/mocks"
	mr "github.com/netboxlabs/diode/diode-server/reconciler/mocks"
	"github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

const shutdownTestStream = "shutdown-test-stream"

// blockingBulk counts handled ingest requests. The first one blocks until
// release is closed, or until its ctx ends: the pod is asked to stop while it
// is writing the first entry of a batch.
type blockingBulk struct {
	started chan struct{}
	release chan struct{}
	handled atomic.Int32
}

func (b *blockingBulk) run(ctx context.Context, _ []*reconcilerpb.IngestionLog, _ [][]byte, _ []string) ([]*ops.CreateIngestionLogResult, error) {
	if b.handled.Add(1) == 1 {
		close(b.started)
		select {
		case <-b.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return []*ops.CreateIngestionLogResult{}, nil
}

// startShutdownTestProcessor adds n entries to the stream, then starts a
// processor whose first read takes all of them as one batch. It returns once
// the first entry is being written.
func startShutdownTestProcessor(ctx context.Context, t *testing.T, n int) (*IngestionProcessor, *redis.Client, *blockingBulk, <-chan error) {
	t.Helper()
	s := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: s.Addr()})
	check := redis.NewClient(&redis.Options{Addr: s.Addr()})
	t.Cleanup(func() { _ = check.Close() })

	require.NoError(t, check.XGroupCreateMkStream(ctx, shutdownTestStream, DefaultRedisConsumerGroup, "$").Err())
	reqBytes, err := proto.Marshal(&diodepb.IngestRequest{
		Id:       "req",
		Entities: []*diodepb.Entity{{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: "site"}}}},
	})
	require.NoError(t, err)
	for range n {
		require.NoError(t, check.XAdd(ctx, &redis.XAddArgs{
			Stream: shutdownTestStream,
			Values: map[string]any{"request": string(reqBytes), "ingestion_ts": "1720425600"},
		}).Err())
	}

	bulk := &blockingBulk{started: make(chan struct{}), release: make(chan struct{})}
	mockOps := mr.NewIngestionProcessorOps(t)
	mockOps.On("DefaultBranch", mock.Anything).Return(nil, nil).Maybe()
	mockOps.EXPECT().BulkCreateIngestionLogs(mock.Anything, mock.Anything, mock.Anything, mock.Anything).RunAndReturn(bulk.run)
	mockMetrics := mr.NewMetrics(t)
	mockMetrics.On("RecordHandleMessage", mock.Anything, mock.Anything).Return().Maybe()
	mockMetrics.On("RecordIngestionLogCreate", mock.Anything, mock.Anything).Return().Maybe()

	p := &IngestionProcessor{
		logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		hostname:           "old-pod",
		redisClient:        redis.NewClient(&redis.Options{Addr: s.Addr()}),
		redisStreamClient:  client,
		redisStreamID:      shutdownTestStream,
		redisConsumerGroup: DefaultRedisConsumerGroup,
		ops:                mockOps,
		metrics:            mockMetrics,
	}
	startErr := make(chan error, 1)
	go func() { startErr <- p.Start(ctx) }()

	select {
	case <-bulk.started:
	case <-time.After(5 * time.Second):
		t.Fatal("processor did not start handling the batch")
	}
	return p, check, bulk, startErr
}

func requireNoPendingEntries(t *testing.T, check *redis.Client) {
	t.Helper()
	ctx := context.Background()
	require.Zero(t, check.XLen(ctx, shutdownTestStream).Val(), "entries left in the stream")
	pending, err := check.XPending(ctx, shutdownTestStream, DefaultRedisConsumerGroup).Result()
	require.NoError(t, err)
	require.Zero(t, pending.Count, "entries left pending")
}

// A pod asked to stop finishes the batch it holds, so no entry stays pending
// with a consumer that no pod will use again.
func TestIngestionProcessor_StopFinishesBatchInHand(t *testing.T) {
	p, check, bulk, startErr := startShutdownTestProcessor(context.Background(), t, 5)

	stopped := make(chan error, 1)
	go func() { stopped <- p.Stop() }()

	select {
	case <-stopped:
		t.Fatal("Stop returned while an entry of the batch was still being written")
	case <-time.After(100 * time.Millisecond):
	}
	close(bulk.release)

	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return after the batch finished")
	}
	require.NoError(t, <-startErr)
	require.EqualValues(t, 5, bulk.handled.Load())
	requireNoPendingEntries(t, check)
}

// Cancelling the parent ctx is the same request to stop as Stop.
func TestIngestionProcessor_ParentCancelFinishesBatchInHand(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p, check, bulk, startErr := startShutdownTestProcessor(ctx, t, 5)

	cancel()
	select {
	case <-startErr:
		t.Fatal("Start returned while an entry of the batch was still being written")
	case <-time.After(100 * time.Millisecond):
	}
	close(bulk.release)

	select {
	case err := <-startErr:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return after the batch finished")
	}
	require.EqualValues(t, 5, bulk.handled.Load())
	requireNoPendingEntries(t, check)
	require.NoError(t, p.Stop())
}

// A batch that does not finish within the shutdown timeout is abandoned: the
// loop stops at the entry in hand instead of failing every entry left.
func TestIngestionProcessor_StopAbandonsBatchAfterTimeout(t *testing.T) {
	withShortGracefulShutdown(t, 100*time.Millisecond)
	p, check, bulk, startErr := startShutdownTestProcessor(context.Background(), t, 5)

	stopped := make(chan error, 1)
	go func() { stopped <- p.Stop() }()
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return after the shutdown timeout")
	}
	require.NoError(t, <-startErr)
	require.EqualValues(t, 1, bulk.handled.Load())
	require.EqualValues(t, 5, check.XLen(context.Background(), shutdownTestStream).Val())
}

// An idle processor waits inside a blocking read. Stop must not wait for an
// entry to arrive.
func TestIngestionProcessor_StopWhileIdle(t *testing.T) {
	s := miniredis.RunT(t)
	p := &IngestionProcessor{
		logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		hostname:           "idle-pod",
		redisClient:        redis.NewClient(&redis.Options{Addr: s.Addr()}),
		redisStreamClient:  redis.NewClient(&redis.Options{Addr: s.Addr()}),
		redisStreamID:      shutdownTestStream,
		redisConsumerGroup: DefaultRedisConsumerGroup,
	}
	startErr := make(chan error, 1)
	go func() { startErr <- p.Start(context.Background()) }()

	// Let the loop reach its blocking read.
	require.Eventually(t, func() bool { return s.Exists(shutdownTestStream) }, 5*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)

	stopped := make(chan error, 1)
	go func() { stopped <- p.Stop() }()
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return while the processor was idle")
	}
	require.NoError(t, <-startErr)
}

// Entries that a read in flight receives after Stop is requested belong to the
// batch in hand: they are handled, acknowledged and deleted like any other.
// Entries the read did not receive stay in the stream, undelivered.
func TestIngestionProcessor_StopDuringReadHandlesWhatTheReadReceived(t *testing.T) {
	s := miniredis.RunT(t)
	ctx := context.Background()
	check := redis.NewClient(&redis.Options{Addr: s.Addr()})
	t.Cleanup(func() { _ = check.Close() })

	var handled atomic.Int32
	mockOps := mr.NewIngestionProcessorOps(t)
	mockOps.On("DefaultBranch", mock.Anything).Return(nil, nil).Maybe()
	mockOps.EXPECT().BulkCreateIngestionLogs(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(context.Context, []*reconcilerpb.IngestionLog, [][]byte, []string) ([]*ops.CreateIngestionLogResult, error) {
			handled.Add(1)
			return []*ops.CreateIngestionLogResult{}, nil
		}).Maybe()
	mockMetrics := mr.NewMetrics(t)
	mockMetrics.On("RecordHandleMessage", mock.Anything, mock.Anything).Return().Maybe()
	mockMetrics.On("RecordIngestionLogCreate", mock.Anything, mock.Anything).Return().Maybe()

	p := &IngestionProcessor{
		logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		hostname:           "old-pod",
		redisClient:        redis.NewClient(&redis.Options{Addr: s.Addr()}),
		redisStreamClient:  redis.NewClient(&redis.Options{Addr: s.Addr()}),
		redisStreamID:      shutdownTestStream,
		redisConsumerGroup: DefaultRedisConsumerGroup,
		ops:                mockOps,
		metrics:            mockMetrics,
	}
	startErr := make(chan error, 1)
	go func() { startErr <- p.Start(ctx) }()
	require.Eventually(t, func() bool { return s.Exists(shutdownTestStream) }, 5*time.Second, 10*time.Millisecond)
	time.Sleep(100 * time.Millisecond)

	stopped := make(chan error, 1)
	go func() { stopped <- p.Stop() }()
	time.Sleep(20 * time.Millisecond)

	reqBytes, err := proto.Marshal(&diodepb.IngestRequest{
		Id:       "req",
		Entities: []*diodepb.Entity{{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: "site"}}}},
	})
	require.NoError(t, err)
	for range 5 {
		require.NoError(t, check.XAdd(ctx, &redis.XAddArgs{
			Stream: shutdownTestStream,
			Values: map[string]any{"request": string(reqBytes), "ingestion_ts": "1720425600"},
		}).Err())
	}

	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return")
	}
	require.NoError(t, <-startErr)

	pending, err := check.XPending(ctx, shutdownTestStream, DefaultRedisConsumerGroup).Result()
	require.NoError(t, err)
	require.Zero(t, pending.Count, "entries left pending")
	require.EqualValues(t, 5-check.XLen(ctx, shutdownTestStream).Val(), handled.Load(),
		"every entry gone from the stream was handled")
	t.Logf("handled %d of 5 entries before stopping", handled.Load())
}

func newIdleShutdownTestProcessor(t *testing.T) (*IngestionProcessor, *miniredis.Miniredis) {
	t.Helper()
	s := miniredis.RunT(t)
	return &IngestionProcessor{
		logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		hostname:           "pod",
		redisClient:        redis.NewClient(&redis.Options{Addr: s.Addr()}),
		redisStreamClient:  redis.NewClient(&redis.Options{Addr: s.Addr()}),
		redisStreamID:      shutdownTestStream,
		redisConsumerGroup: DefaultRedisConsumerGroup,
	}, s
}

// Stop on a processor that never started only closes its clients.
func TestIngestionProcessor_StopWhenStartNeverRan(t *testing.T) {
	p, _ := newIdleShutdownTestProcessor(t)
	stopped := make(chan error, 1)
	go func() { stopped <- p.Stop() }()
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return")
	}
}

// Start, and so Stop, wait for a graph-history prune in flight: callers may
// release the database pool as soon as they return.
func TestIngestionProcessor_StopWaitsForPruneInFlight(t *testing.T) {
	graphRepo := new(gm.Repository)
	inPrune := make(chan struct{})
	release := make(chan struct{})
	var once atomic.Bool
	graphRepo.EXPECT().PruneSnapshotSightings(mock.Anything, mock.Anything).
		RunAndReturn(func(context.Context, graph.PruneSnapshotSightingsParams) (graph.PruneSnapshotSightingsResult, error) {
			if once.CompareAndSwap(false, true) {
				close(inPrune)
				<-release
			}
			return graph.PruneSnapshotSightingsResult{Locked: true}, nil
		})
	graphRepo.EXPECT().EmptyExpiredSnapshotMetadata(mock.Anything, mock.Anything).Return(false, nil).Maybe()

	p, _ := newIdleShutdownTestProcessor(t)
	p.Config = Config{GraphSnapshotHistoryRetentionDays: 2}
	p.graphService = graph.NewService(graphRepo, slog.New(slog.DiscardHandler))
	p.graphPruneInterval = time.Millisecond

	startErr := make(chan error, 1)
	go func() { startErr <- p.Start(context.Background()) }()
	select {
	case <-inPrune:
	case <-time.After(5 * time.Second):
		t.Fatal("no prune ran")
	}

	stopped := make(chan error, 1)
	go func() { stopped <- p.Stop() }()
	// Longer than the read block, so the consume loop has exited by now.
	select {
	case <-startErr:
		t.Fatal("Start returned while a prune was in flight")
	case <-stopped:
		t.Fatal("Stop returned while a prune was in flight")
	case <-time.After(1500 * time.Millisecond):
	}
	close(release)

	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return after the prune finished")
	}
	require.NoError(t, <-startErr)
}
