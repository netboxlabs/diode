package reconciler_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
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

// transformConfig returns a reconciler config whose transform script is the
// given Bloblang source, written to a temporary file. An empty script leaves
// the transform unconfigured.
func transformConfig(t *testing.T, redisAddr, script string) reconciler.Config {
	t.Helper()
	setupEnv(redisAddr)
	t.Cleanup(teardownEnv)
	var cfg reconciler.Config
	envconfig.MustProcess("", &cfg)
	if script != "" {
		path := filepath.Join(t.TempDir(), "transform.blobl")
		require.NoError(t, os.WriteFile(path, []byte(script), 0o600))
		cfg.TransformFile = path
	}
	return cfg
}

// ingestThrough sends req through a running ingestion processor configured
// with script and returns the entities that reached ingestion-log creation.
func ingestThrough(t *testing.T, script string, req *diodepb.IngestRequest) []*diodepb.Entity {
	t.Helper()
	ctx := context.Background()
	s := miniredis.RunT(t)

	cfg := transformConfig(t, s.Addr(), script)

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
		mockOps, mockMetrics)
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

func TestTransform_ScriptRewritesEntityFields(t *testing.T) {
	got := ingestThrough(t, `root.site.name = this.site.name.uppercase()`, request("app", site("dc-east")))

	requireEntities(t, []*diodepb.Entity{site("DC-EAST")}, got)
}

func device(name, siteName string) *diodepb.Entity {
	return &diodepb.Entity{Entity: &diodepb.Entity_Device{Device: &diodepb.Device{Name: proto.String(name), Site: &diodepb.Site{Name: siteName}}}}
}

func TestTransform_UnconfiguredLeavesEntitiesUnchanged(t *testing.T) {
	got := ingestThrough(t, "", request("app", site("dc-east")))

	requireEntities(t, []*diodepb.Entity{site("dc-east")}, got)
}

func TestTransform_ScriptThatDoesNotCompileFailsProcessorConstruction(t *testing.T) {
	s := miniredis.RunT(t)
	cfg := transformConfig(t, s.Addr(), `root.site.name = this.site.name.(`)
	redisClient := redis.NewClient(&redis.Options{Addr: s.Addr()})
	t.Cleanup(func() { _ = redisClient.Close() })

	_, err := reconciler.NewIngestionProcessor(context.Background(), slog.Default(), cfg,
		redisClient, redisClient, reconciler.DefaultRedisStreamID, reconciler.DefaultRedisConsumerGroup,
		mocks.NewIngestionProcessorOps(t), mocks.NewMetrics(t))

	require.ErrorContains(t, err, "compiling transform script")
}

func TestTransform_DeletedRootDropsTheEntity(t *testing.T) {
	script := `root = if this.site.name == "drop-me" { deleted() }`

	got := ingestThrough(t, script, request("app", site("drop-me"), site("keep-me")))

	requireEntities(t, []*diodepb.Entity{site("keep-me")}, got)
}

func TestTransform_ArrayRootFansOutIntoSeveralEntities(t *testing.T) {
	script := `root = [this, {"site": {"name": this.site.name + "-dr"}}]`

	got := ingestThrough(t, script, request("app", site("dc-east")))

	requireEntities(t, []*diodepb.Entity{site("dc-east"), site("dc-east-dr")}, got)
}

func TestTransform_ScriptCanChangeTheEntityType(t *testing.T) {
	script := `root = if this.device != null { {"virtual_machine": {"name": this.device.name}} }`

	got := ingestThrough(t, script, request("app", device("node-1", "lab")))

	requireEntities(t, []*diodepb.Entity{
		{Entity: &diodepb.Entity_VirtualMachine{VirtualMachine: &diodepb.VirtualMachine{Name: "node-1"}}},
	}, got)
}

func TestTransform_ProducerAppNameIsReadableAsMetadata(t *testing.T) {
	script := `root.site.name = if @producer_app_name == "meraki" { "meraki-" + this.site.name }`

	got := ingestThrough(t, script, request("meraki", site("london")))

	requireEntities(t, []*diodepb.Entity{site("meraki-london")}, got)
}

func TestTransform_RuntimeErrorKeepsTheOriginalEntity(t *testing.T) {
	script := `root.site.name = this.site.name.number()`

	got := ingestThrough(t, script, request("app", site("not-a-number")))

	requireEntities(t, []*diodepb.Entity{site("not-a-number")}, got)
}

func TestTransform_OutputWithUnknownFieldKeepsTheOriginalEntity(t *testing.T) {
	// The rename alone would be valid: the typo next to it must void the
	// whole result, not just be dropped.
	script := "root.site.name = \"renamed\"\nroot.site.nmae = \"typo\""

	got := ingestThrough(t, script, request("app", site("dc-east")))

	requireEntities(t, []*diodepb.Entity{site("dc-east")}, got)
}
