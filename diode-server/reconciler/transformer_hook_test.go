package reconciler_test

import (
	"context"
	"log/slog"
	"os"
	"sync"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/kelseyhightower/envconfig"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/netboxdiodeplugin"
	"github.com/netboxlabs/diode/diode-server/reconciler"
	"github.com/netboxlabs/diode/diode-server/reconciler/mocks"
	reconops "github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

// ingestThrough sends req through a running ingestion processor built with
// opts and returns the entities that reached ingestion-log creation.
func ingestThrough(t *testing.T, req *diodepb.IngestRequest, opts ...reconciler.ProcessorOption) []*diodepb.Entity {
	t.Helper()
	ctx := context.Background()
	s := miniredis.RunT(t)

	setupEnv(s.Addr())
	t.Cleanup(teardownEnv)
	var cfg reconciler.Config
	envconfig.MustProcess("", &cfg)

	var (
		mu  sync.Mutex
		got []*diodepb.Entity
	)
	mockOps := mocks.NewIngestionProcessorOps(t)
	mockOps.On("DefaultBranch", mock.Anything).Return((*netboxdiodeplugin.Branch)(nil), nil).Maybe()
	mockOps.On("BulkCreateIngestionLogs", mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(func(_ context.Context, logs []*reconcilerpb.IngestionLog, _ [][]byte, _ []string) ([]*reconops.CreateIngestionLogResult, error) {
			mu.Lock()
			defer mu.Unlock()
			results := make([]*reconops.CreateIngestionLogResult, len(logs))
			for i, l := range logs {
				got = append(got, l.GetEntity())
				results[i] = &reconops.CreateIngestionLogResult{ID: int32(i + 1), IngestionLog: l}
			}
			return results, nil
		}).Maybe()
	mockMetrics := mocks.NewMetrics(t)
	mockMetrics.On("RecordHandleMessage", mock.Anything, mock.Anything).Return().Maybe()
	mockMetrics.On("RecordIngestionLogCreate", mock.Anything, mock.Anything).Return().Maybe()

	redisClient := redis.NewClient(&redis.Options{Addr: s.Addr(), DB: 0})
	t.Cleanup(func() { _ = redisClient.Close() })
	redisStreamClient := redis.NewClient(&redis.Options{Addr: s.Addr(), DB: 1})
	t.Cleanup(func() { _ = redisStreamClient.Close() })

	processor, err := reconciler.NewIngestionProcessor(ctx, slog.New(slog.NewTextHandler(os.Stdout, nil)), cfg,
		redisClient, redisStreamClient, reconciler.DefaultRedisStreamID, reconciler.DefaultRedisConsumerGroup,
		mockOps, mockMetrics, opts...)
	require.NoError(t, err)

	createConsumerGroup(ctx, t, redisStreamClient)
	go func() { _ = processor.Start(ctx) }()

	reqBytes, err := proto.Marshal(req)
	require.NoError(t, err)
	require.NoError(t, redisStreamClient.XAdd(ctx, &redis.XAddArgs{
		Stream: reconciler.DefaultRedisStreamID,
		Values: map[string]any{
			"request":      string(testCompressBrotli(t, reqBytes)),
			"encoding":     "br",
			"ingestion_ts": "1720425600",
		},
	}).Err())

	require.Eventually(t, func() bool {
		n, err := redisStreamClient.XLen(ctx, reconciler.DefaultRedisStreamID).Result()
		return err == nil && n == 0
	}, 2*time.Second, 20*time.Millisecond, "stream not drained")
	require.NoError(t, processor.Stop())

	mu.Lock()
	defer mu.Unlock()
	return got
}

func requireEntities(t *testing.T, want, got []*diodepb.Entity) {
	t.Helper()
	text := func(es []*diodepb.Entity) []string {
		out := make([]string, len(es))
		for i, e := range es {
			out[i] = prototext.Format(e)
		}
		return out
	}
	require.Equal(t, text(want), text(got))
}

func site(name string) *diodepb.Entity {
	return &diodepb.Entity{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: name}}}
}

func request(producer string, entities ...*diodepb.Entity) *diodepb.IngestRequest {
	return &diodepb.IngestRequest{Id: "req-1", ProducerAppName: producer, Entities: entities}
}

// renameSites is a transformer that upper-cases every site name.
type renameSites struct{}

func (renameSites) Transform(_ context.Context, req *diodepb.IngestRequest) {
	for _, e := range req.GetEntities() {
		if s := e.GetSite(); s != nil {
			s.Name = strings.ToUpper(s.Name)
		}
	}
}

func TestEntityTransformer_RewritesEntitiesBeforeIngestionLogs(t *testing.T) {
	got := ingestThrough(t, request("app", site("dc-east")), reconciler.WithEntityTransformer(renameSites{}))

	requireEntities(t, []*diodepb.Entity{site("DC-EAST")}, got)
}

func TestEntityTransformer_NoneLeavesEntitiesUnchanged(t *testing.T) {
	got := ingestThrough(t, request("app", site("dc-east")))

	requireEntities(t, []*diodepb.Entity{site("dc-east")}, got)
}
