package reconciler

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/graph"
	gm "github.com/netboxlabs/diode/diode-server/graph/mocks"
	"github.com/netboxlabs/diode/diode-server/netboxdiodeplugin"
	mnp "github.com/netboxlabs/diode/diode-server/netboxdiodeplugin/mocks"
	mr "github.com/netboxlabs/diode/diode-server/reconciler/mocks"
	"github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

// The entities of one message share one graph request: a nested entity that
// several entities share is written once, with the request metadata.
func TestHandleStreamMessageSharesNestedGraphNodesWithinARequest(t *testing.T) {
	ctx := context.Background()
	logger := slog.New(slog.DiscardHandler)

	graphRepo := new(gm.Repository)
	graphRepo.EXPECT().InTx(mock.Anything, mock.Anything).
		RunAndReturn(func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) })
	graphRepo.EXPECT().FindNodeByContentHash(mock.Anything, mock.Anything).Return(graph.Node{}, graph.ErrNotFound)
	nodeWrites := map[string]int{}
	var nextID int64
	graphRepo.EXPECT().UpsertNode(mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, arg graph.UpsertNodeParams) (graph.Node, error) {
			nodeWrites[arg.NodeType]++
			nextID++
			return graph.Node{ID: nextID, ExternalID: arg.ExternalID, NodeType: arg.NodeType, Data: json.RawMessage(`{}`)}, nil
		})
	graphRepo.EXPECT().FindLatestSnapshotByHash(mock.Anything, mock.Anything).Return(graph.Snapshot{ID: 1}, nil)
	var snapshotMetadata []json.RawMessage
	graphRepo.EXPECT().RecordSnapshotMetadata(mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, arg graph.RecordSnapshotMetadataParams) error {
			snapshotMetadata = append(snapshotMetadata, arg.Metadata)
			return nil
		})
	graphRepo.EXPECT().UpsertEdge(mock.Anything, mock.Anything).Return(nil)

	mockRedisStreamClient := new(mr.RedisClient)
	mockNbClient := new(mnp.NetBoxAPI)
	mockRepository := new(mr.Repository)
	mockMetrics := mr.NewMetrics(t)
	p := &IngestionProcessor{
		redisClient:       new(mr.RedisClient),
		redisStreamClient: mockRedisStreamClient,
		logger:            logger,
		ops:               NewOps(mockRepository, mockNbClient, logger, nil),
		metrics:           mockMetrics,
		graphService:      graph.NewService(graphRepo, logger),
	}

	device := func(name string) *diodepb.Entity {
		return &diodepb.Entity{Entity: &diodepb.Entity_Device{Device: &diodepb.Device{
			Name: strPtr(name),
			Site: &diodepb.Site{Name: "site-1"},
		}}}
	}
	reqMeta, err := structpb.NewStruct(map[string]any{"run_id": "run-1"})
	require.NoError(t, err)
	reqBytes, err := proto.Marshal(&diodepb.IngestRequest{
		Id:       "req123",
		Entities: []*diodepb.Entity{device("dev-1"), device("dev-2")},
		Metadata: reqMeta,
	})
	require.NoError(t, err)
	msg := redis.XMessage{ID: "1", Values: map[string]any{
		"request":      string(testCompressBrotli(t, reqBytes)),
		"encoding":     "br",
		"ingestion_ts": "1720425600",
	}}

	mockNbClient.On("GetDefaultBranch", mock.Anything).Return((*netboxdiodeplugin.Branch)(nil), nil)
	mockRepository.EXPECT().WithDedupLocks(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ []string, fn func(ops.DedupRepository) error) error {
			return fn(mockRepository)
		})
	mockRepository.On("FindPriorIngestionLogsByEntityHashes", mock.Anything, mock.Anything).Return(map[string]*ops.PriorIngestionLog{}, nil)
	mockRepository.On("BulkCreateIngestionLogs", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(
		func(_ context.Context, logs []*reconcilerpb.IngestionLog, _ [][]byte, _ []string) map[string]int32 {
			result := make(map[string]int32, len(logs))
			for i, l := range logs {
				result[l.Id] = int32(i + 1)
			}
			return result
		}, nil)
	mockRedisStreamClient.On("XAck", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(redis.NewIntCmd(ctx))
	mockRedisStreamClient.On("XDel", mock.Anything, mock.Anything, mock.Anything).Return(redis.NewIntCmd(ctx))
	mockMetrics.On("RecordHandleMessage", mock.Anything, mock.Anything).Return()
	mockMetrics.On("RecordIngestionLogCreate", mock.Anything, mock.Anything).Return()
	mockMetrics.On("RecordGraphUpsert", mock.Anything, true, "dcim.device", mock.Anything).Return().Twice()

	require.NoError(t, p.handleStreamMessage(ctx, msg))

	assert.Equal(t, 2, nodeWrites["Device"])
	assert.Equal(t, 1, nodeWrites["Site"], "the second device must reuse the site of the first")
	require.Len(t, snapshotMetadata, 3, "one snapshot metadata record per node written")
	for _, md := range snapshotMetadata {
		var m map[string]any
		require.NoError(t, json.Unmarshal(md, &m))
		assert.Equal(t, "run-1", m["run_id"])
	}
}

// The processor prunes graph history on its interval with the configured
// retention, and stops when its context ends.
func TestPruneGraphHistoryRunsUntilContextEnds(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	graphRepo := new(gm.Repository)
	pruned := make(chan graph.PruneSnapshotSightingsParams, 10)
	graphRepo.EXPECT().PruneSnapshotSightings(mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, arg graph.PruneSnapshotSightingsParams) (graph.PruneSnapshotSightingsResult, error) {
			select {
			case pruned <- arg:
			default:
			}
			return graph.PruneSnapshotSightingsResult{Locked: true}, nil
		})
	graphRepo.EXPECT().EmptyExpiredSnapshotMetadata(mock.Anything, mock.Anything).Return(false, nil)

	p := &IngestionProcessor{
		Config:             Config{GraphSnapshotHistoryRetentionDays: 2},
		logger:             logger,
		graphService:       graph.NewService(graphRepo, logger),
		graphPruneInterval: time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.pruneGraphHistory(ctx)
	}()

	select {
	case arg := <-pruned:
		assert.WithinDuration(t, time.Now().Add(-48*time.Hour), arg.OlderThan, time.Minute)
	case <-time.After(5 * time.Second):
		t.Fatal("no prune ran")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("pruning did not stop after the context ended")
	}
}
