//go:build integration_test

package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/netboxlabs/diode/diode-server/dbstore/postgres"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/graph"
)

func upsertTestNode(t *testing.T, repo *postgres.GraphRepository, externalID, data string) graph.Node {
	t.Helper()
	node, err := repo.UpsertNode(context.Background(), graph.UpsertNodeParams{
		ExternalID: externalID,
		NodeType:   "Device",
		Data:       json.RawMessage(data),
		Metadata:   json.RawMessage(`{"source_match": {"diode_id": "` + externalID + `"}}`),
	})
	require.NoError(t, err)
	return node
}

func countNodes(t *testing.T, pool *pgxpool.Pool, externalID string) int {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT count(*) FROM graph_nodes WHERE external_id = $1`, externalID).Scan(&n))
	return n
}

func TestGraphRepository_InTx(t *testing.T) {
	pool := startMigratedPostgres(t)
	repo := postgres.NewGraphRepository(pool)
	ctx := context.Background()

	t.Run("commits when fn succeeds", func(t *testing.T) {
		err := repo.InTx(ctx, func(ctx context.Context) error {
			_, err := repo.UpsertNode(ctx, graph.UpsertNodeParams{
				ExternalID: "committed-in-tx", NodeType: "Device",
				Data: json.RawMessage(`{}`), Metadata: json.RawMessage(`{}`),
			})
			return err
		})
		require.NoError(t, err)
		assert.Equal(t, 1, countNodes(t, pool, "committed-in-tx"))
	})

	t.Run("rolls back every write when fn fails", func(t *testing.T) {
		boom := errors.New("boom")
		err := repo.InTx(ctx, func(ctx context.Context) error {
			_, err := repo.UpsertNode(ctx, graph.UpsertNodeParams{
				ExternalID: "rolled-back", NodeType: "Device",
				Data: json.RawMessage(`{}`), Metadata: json.RawMessage(`{}`),
			})
			require.NoError(t, err)
			// A read with the same context sees the uncommitted row.
			_, err = repo.FindNode(ctx, graph.FindNodeParams{NodeType: "Device", ExternalID: "rolled-back"})
			require.NoError(t, err)
			return boom
		})
		require.ErrorIs(t, err, boom)
		assert.Equal(t, 0, countNodes(t, pool, "rolled-back"))
	})

	t.Run("a nested call joins the open transaction", func(t *testing.T) {
		boom := errors.New("boom")
		err := repo.InTx(ctx, func(ctx context.Context) error {
			require.NoError(t, repo.InTx(ctx, func(ctx context.Context) error {
				_, err := repo.UpsertNode(ctx, graph.UpsertNodeParams{
					ExternalID: "nested", NodeType: "Device",
					Data: json.RawMessage(`{}`), Metadata: json.RawMessage(`{}`),
				})
				return err
			}))
			return boom
		})
		require.ErrorIs(t, err, boom)
		assert.Equal(t, 0, countNodes(t, pool, "nested"), "the outer rollback must undo the nested write")
	})
}

func TestGraphRepository_InTx_DeadlockIsTxConflict(t *testing.T) {
	pool := startMigratedPostgres(t)
	repo := postgres.NewGraphRepository(pool)
	ctx := context.Background()

	upsertTestNode(t, repo, "a", `{"v": 0}`)
	upsertTestNode(t, repo, "b", `{"v": 0}`)

	write := func(ctx context.Context, externalID, data string) error {
		_, _, err := repo.UpdateNodeIfChanged(ctx, graph.UpdateNodeIfChangedParams{
			NodeType: "Device", ExternalID: externalID,
			Data: json.RawMessage(data), Metadata: json.RawMessage(`{}`),
		})
		return err
	}

	// Each transaction locks one row, waits until the other holds its row,
	// then asks for the other row. Postgres aborts one of them.
	var bothLocked sync.WaitGroup
	bothLocked.Add(2)
	run := func(first, second, data string) error {
		return repo.InTx(ctx, func(ctx context.Context) error {
			if err := write(ctx, first, data); err != nil {
				bothLocked.Done()
				return err
			}
			bothLocked.Done()
			bothLocked.Wait()
			return write(ctx, second, data)
		})
	}

	errs := make(chan error, 2)
	go func() { errs <- run("a", "b", `{"v": 1}`) }()
	go func() { errs <- run("b", "a", `{"v": 2}`) }()

	var conflicts, successes int
	for range 2 {
		err := <-errs
		switch {
		case err == nil:
			successes++
		case errors.Is(err, graph.ErrTxConflict):
			conflicts++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	assert.Equal(t, 1, conflicts)
	assert.Equal(t, 1, successes)
}

func TestGraphRepository_UpdateNodeIfChanged(t *testing.T) {
	pool := startMigratedPostgres(t)
	repo := postgres.NewGraphRepository(pool)
	ctx := context.Background()

	const id = "dev-1"
	created := upsertTestNode(t, repo, id, `{"name": "a"}`)
	entityMetadata := json.RawMessage(`{"source_match": {"diode_id": "dev-1"}}`)

	update := func(data, requestMetadata string) (graph.Node, bool) {
		t.Helper()
		node, wrote, err := repo.UpdateNodeIfChanged(ctx, graph.UpdateNodeIfChangedParams{
			NodeType: "Device", ExternalID: id,
			Data:            json.RawMessage(data),
			Metadata:        entityMetadata,
			RequestMetadata: json.RawMessage(requestMetadata),
			CountSighting:   true,
		})
		require.NoError(t, err)
		return node, wrote
	}
	updateEntityMetadata := func(data, metadata string) (graph.Node, bool) {
		t.Helper()
		node, wrote, err := repo.UpdateNodeIfChanged(ctx, graph.UpdateNodeIfChangedParams{
			NodeType: "Device", ExternalID: id,
			Data:            json.RawMessage(data),
			Metadata:        json.RawMessage(metadata),
			RequestMetadata: json.RawMessage(`{}`),
			CountSighting:   true,
		})
		require.NoError(t, err)
		return node, wrote
	}
	updateHashed := func(data, contentHash string) bool {
		t.Helper()
		_, wrote, err := repo.UpdateNodeIfChanged(ctx, graph.UpdateNodeIfChangedParams{
			NodeType: "Device", ExternalID: id,
			Data:            json.RawMessage(data),
			Metadata:        entityMetadata,
			RequestMetadata: json.RawMessage(`{}`),
			ContentHash:     &contentHash,
			CountSighting:   true,
		})
		require.NoError(t, err)
		return wrote
	}
	xmin := func() uint32 {
		t.Helper()
		var v uint32
		require.NoError(t, pool.QueryRow(ctx, `SELECT xmin::text::bigint FROM graph_nodes WHERE external_id = $1`, id).Scan(&v))
		return v
	}

	t.Run("same data is not written", func(t *testing.T) {
		before := xmin()
		_, wrote := update(`{"name": "a"}`, `{}`)
		assert.False(t, wrote)
		assert.Equal(t, before, xmin(), "the row must not get a new version")
	})

	t.Run("only a new run_id is not a change", func(t *testing.T) {
		_, wrote := update(`{"name": "a"}`, `{"run_id": "run-2"}`)
		assert.False(t, wrote)
	})

	t.Run("only a new entity-level run_id is not a change", func(t *testing.T) {
		before := xmin()
		_, wrote := updateEntityMetadata(`{"name": "a"}`,
			`{"job_id": "job-1", "run_id": "run-2", "source_match": {"diode_id": "dev-1"}}`)
		assert.False(t, wrote)
		assert.Equal(t, before, xmin(), "the row must not get a new version")
	})

	t.Run("changed data is written and counted", func(t *testing.T) {
		node, wrote := update(`{"name": "b"}`, `{"run_id": "run-3"}`)
		require.True(t, wrote)
		assert.JSONEq(t, `{"name": "b"}`, string(node.Data))
		assert.Equal(t, created.DuplicateCount+1, node.DuplicateCount)
		assert.True(t, node.UpdatedAt.After(created.UpdatedAt))
		assert.JSONEq(t, `{"run_id": "run-3", "source_match": {"diode_id": "dev-1"}}`, string(node.Metadata))
	})

	t.Run("a stale last_seen_ts is refreshed with the latest run_id", func(t *testing.T) {
		current, err := repo.FindNode(ctx, graph.FindNodeParams{NodeType: "Device", ExternalID: id})
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `UPDATE graph_nodes SET last_seen_ts = NOW() - INTERVAL '2 hours' WHERE external_id = $1`, id)
		require.NoError(t, err)

		node, wrote := update(`{"name": "b"}`, `{"run_id": "run-4"}`)
		require.True(t, wrote)
		assert.JSONEq(t, string(current.Data), string(node.Data))
		assert.True(t, node.LastSeenTs.After(*current.LastSeenTs))
		assert.JSONEq(t, `{"run_id": "run-4", "source_match": {"diode_id": "dev-1"}}`, string(node.Metadata))
	})

	t.Run("a changed source_match is written", func(t *testing.T) {
		node, wrote := updateEntityMetadata(`{"name": "b"}`,
			`{"source_match": {"diode_id": "dev-1", "netbox_id": 5}}`)
		require.True(t, wrote)
		assert.JSONEq(t, `{"run_id": "run-4", "source_match": {"diode_id": "dev-1", "netbox_id": 5}}`, string(node.Metadata))
	})

	t.Run("a new content hash is written", func(t *testing.T) {
		assert.True(t, updateHashed(`{"device": {"name": "b", "metadata": {"run_id": "run-5"}}}`, "hash-1"))
	})

	t.Run("with the same content hash, other metadata in the data is not a change", func(t *testing.T) {
		before := xmin()
		assert.False(t, updateHashed(`{"device": {"name": "b", "metadata": {"run_id": "run-6"}}}`, "hash-1"))
		assert.Equal(t, before, xmin(), "the row must not get a new version")
	})

	t.Run("a missing node writes nothing", func(t *testing.T) {
		_, wrote, err := repo.UpdateNodeIfChanged(ctx, graph.UpdateNodeIfChangedParams{
			NodeType: "Device", ExternalID: "missing",
			Data: json.RawMessage(`{}`), Metadata: json.RawMessage(`{}`),
		})
		require.NoError(t, err)
		assert.False(t, wrote)
	})
}

func TestGraphRepository_UpsertEdge_SkipsUnchangedProperties(t *testing.T) {
	pool := startMigratedPostgres(t)
	repo := postgres.NewGraphRepository(pool)
	ctx := context.Background()

	src := upsertTestNode(t, repo, "src", `{}`)
	dst := upsertTestNode(t, repo, "dst", `{}`)
	upsert := func(props string) {
		t.Helper()
		require.NoError(t, repo.UpsertEdge(ctx, graph.UpsertEdgeParams{
			SourceNodeID: src.ID, TargetNodeID: dst.ID, EdgeType: "BELONGS_TO", Properties: json.RawMessage(props),
		}))
	}
	edgeXmin := func() uint32 {
		t.Helper()
		var v uint32
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT xmin::text::bigint FROM graph_edges WHERE source_node_id = $1 AND target_node_id = $2`,
			src.ID, dst.ID).Scan(&v))
		return v
	}

	upsert(`{"port_state": "open"}`)
	before := edgeXmin()

	upsert(`{"port_state": "open"}`)
	assert.Equal(t, before, edgeXmin(), "same properties must not create a new row version")

	upsert(`{"port_state": "closed"}`)
	assert.NotEqual(t, before, edgeXmin())
}

// Ingesting the same entity again must not rewrite its nodes or edges.
func TestGraphService_ReingestingAnUnchangedEntityWritesNoNodeOrEdge(t *testing.T) {
	pool := startMigratedPostgres(t)
	repo := postgres.NewGraphRepository(pool)
	svc := graph.NewService(repo, slog.New(slog.DiscardHandler))
	ctx := context.Background()

	entity := &diodepb.Entity{Entity: &diodepb.Entity_Device{Device: &diodepb.Device{
		Name: ptr("dev-1"),
		Site: &diodepb.Site{Name: "site-1"},
	}}}

	_, err := svc.UpsertEntity(ctx, entity, map[string]any{"run_id": "run-1"})
	require.NoError(t, err)
	before := rowVersions(t, pool)
	require.Len(t, before, 4, "two nodes and two edges")

	_, err = svc.UpsertEntity(ctx, entity, map[string]any{"run_id": "run-2"})
	require.NoError(t, err)
	assert.Equal(t, before, rowVersions(t, pool))

	// Each ingestion still records its run in the snapshot metadata.
	var runs int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(DISTINCT metadata->>'run_id') FROM graph_node_snapshot_history`).Scan(&runs))
	assert.Equal(t, 2, runs)
}

// Discovery puts the run in each entity's own metadata. A new run of the same
// data must not rewrite its nodes or edges either, and each run must still
// find the nodes it saw.
func TestGraphService_ReingestingWithANewEntityLevelRunWritesNoNodeOrEdge(t *testing.T) {
	pool := startMigratedPostgres(t)
	repo := postgres.NewGraphRepository(pool)
	svc := graph.NewService(repo, slog.New(slog.DiscardHandler))
	ctx := context.Background()

	entity := func(runID string) *diodepb.Entity {
		metadata, err := structpb.NewStruct(map[string]any{
			"job_id":       "job-1",
			"run_id":       runID,
			"source_match": map[string]any{"netbox_id": 5},
		})
		require.NoError(t, err)
		return &diodepb.Entity{Entity: &diodepb.Entity_Device{Device: &diodepb.Device{
			Name:     ptr("dev-1"),
			Site:     &diodepb.Site{Name: "site-1"},
			Metadata: metadata,
		}}}
	}

	_, err := svc.UpsertEntity(ctx, entity("run-1"))
	require.NoError(t, err)
	before := rowVersions(t, pool)
	require.Len(t, before, 4, "two nodes and two edges")

	_, err = svc.UpsertEntity(ctx, entity("run-2"))
	require.NoError(t, err)
	assert.Equal(t, before, rowVersions(t, pool))

	var duplicateCount int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT duplicate_count FROM graph_nodes WHERE node_type = 'Device'`).Scan(&duplicateCount))
	assert.Equal(t, 1, duplicateCount)

	for _, run := range []string{"run-1", "run-2"} {
		nodes, err := repo.ListNodesBySnapshotMetadata(ctx, graph.ListNodesBySnapshotMetadataParams{
			MetadataFilter: json.RawMessage(`{"run_id": "` + run + `"}`),
			Limit:          100,
		})
		require.NoError(t, err)
		require.Len(t, nodes, 1, run)
		assert.Equal(t, "Device", nodes[0].NodeType, run)
		var seen map[string]any
		require.NoError(t, json.Unmarshal(nodes[0].SnapshotMetadata, &seen))
		assert.Equal(t, run, seen["run_id"], "the run's own metadata, not the node's")
	}
}

// The hourly refresh writes a node whose content did not change. That write
// must not count as an update to propagate, or every node that refers to it
// is rewritten too.
func TestGraphService_RefreshWithoutContentChangeDoesNotRewriteReferencingNodes(t *testing.T) {
	pool := startMigratedPostgres(t)
	repo := postgres.NewGraphRepository(pool)
	svc := graph.NewService(repo, slog.New(slog.DiscardHandler))
	ctx := context.Background()

	runMetadata := func(runID string, netboxID int) *structpb.Struct {
		metadata, err := structpb.NewStruct(map[string]any{
			"job_id":       "job-1",
			"run_id":       runID,
			"source_match": map[string]any{"netbox_id": netboxID},
		})
		require.NoError(t, err)
		return metadata
	}
	entity := func(runID, siteDescription string) *diodepb.Entity {
		return &diodepb.Entity{Entity: &diodepb.Entity_Device{Device: &diodepb.Device{
			Name: ptr("dev-1"),
			Site: &diodepb.Site{
				Name:        "site-1",
				Description: ptr(siteDescription),
				Metadata:    runMetadata(runID, 1),
			},
			Metadata: runMetadata(runID, 5),
		}}}
	}
	nodeVersion := func(nodeType string) string {
		t.Helper()
		var v string
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT xmin::text FROM graph_nodes WHERE node_type = $1`, nodeType).Scan(&v))
		return v
	}

	_, err := svc.UpsertEntity(ctx, entity("run-1", "a"))
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE graph_nodes SET last_seen_ts = NOW() - INTERVAL '2 hours' WHERE node_type = 'Site'`)
	require.NoError(t, err)
	site, device := nodeVersion("Site"), nodeVersion("Device")

	_, err = svc.UpsertEntity(ctx, entity("run-2", "a"))
	require.NoError(t, err)
	assert.NotEqual(t, site, nodeVersion("Site"), "the stale site is refreshed")
	assert.Equal(t, device, nodeVersion("Device"), "the device that refers to the site is not rewritten")

	// A real change to the site still updates the one device.
	_, err = svc.UpsertEntity(ctx, entity("run-3", "b"))
	require.NoError(t, err)
	var devices int
	var description string
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*), max(data->'device'->'site'->>'description') FROM graph_nodes WHERE node_type = 'Device'`).
		Scan(&devices, &description))
	assert.Equal(t, 1, devices)
	assert.Equal(t, "b", description)
}

// rowVersions returns the row version (xmin) of every graph node and edge.
func rowVersions(t *testing.T, pool *pgxpool.Pool) map[string]string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT 'node:' || id, xmin::text FROM graph_nodes
		UNION ALL
		SELECT 'edge:' || id, xmin::text FROM graph_edges`)
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var key, xmin string
		require.NoError(t, rows.Scan(&key, &xmin))
		out[key] = xmin
	}
	require.NoError(t, rows.Err())
	return out
}

// The entities of one request share nested nodes: a site that three devices
// refer to is processed once per request, so it gets one metadata row per
// run instead of one per device.
func TestGraphService_RequestProcessesSharedNodesOnce(t *testing.T) {
	pool := startMigratedPostgres(t)
	repo := postgres.NewGraphRepository(pool)
	svc := graph.NewService(repo, slog.New(slog.DiscardHandler))
	ctx := context.Background()

	device := func(name string) *diodepb.Entity {
		return &diodepb.Entity{Entity: &diodepb.Entity_Device{Device: &diodepb.Device{
			Name: ptr(name),
			Site: &diodepb.Site{Name: "site-1"},
		}}}
	}
	ingest := func(runID string) {
		t.Helper()
		req := svc.NewRequest(map[string]any{"run_id": runID})
		for _, name := range []string{"dev-1", "dev-2", "dev-3"} {
			_, err := req.UpsertEntity(ctx, device(name))
			require.NoError(t, err)
		}
	}
	metadataRows := func(nodeType string) int {
		t.Helper()
		var n int
		require.NoError(t, pool.QueryRow(ctx, `
			SELECT count(*) FROM graph_node_snapshot_history m
			JOIN graph_node_snapshots s ON s.id = m.snapshot_id
			JOIN graph_nodes n ON n.id = s.node_id
			WHERE n.node_type = $1`, nodeType).Scan(&n))
		return n
	}

	ingest("run-1")
	ingest("run-2")
	assert.Equal(t, 2, metadataRows("Site"), "one row per run")
	assert.Equal(t, 6, metadataRows("Device"))

	var sites, siteEdges int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM graph_nodes WHERE node_type = 'Site'`).Scan(&sites))
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*) FROM graph_edges e JOIN graph_nodes n ON n.id = e.target_node_id
		WHERE n.node_type = 'Site'`).Scan(&siteEdges))
	assert.Equal(t, 1, sites)
	assert.Equal(t, 3, siteEdges, "every device still links to the shared site")

	// Each run still finds every node it saw.
	for _, run := range []string{"run-1", "run-2"} {
		nodes, err := repo.ListNodesBySnapshotMetadata(ctx, graph.ListNodesBySnapshotMetadataParams{
			MetadataFilter: json.RawMessage(`{"run_id": "` + run + `"}`),
			Limit:          100,
		})
		require.NoError(t, err)
		assert.Len(t, nodes, 4, run)
	}
}

func ptr[T any](v T) *T { return &v }
