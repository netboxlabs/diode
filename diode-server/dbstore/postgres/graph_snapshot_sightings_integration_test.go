//go:build integration_test

package postgres_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netboxlabs/diode/diode-server/dbstore/postgres"
	"github.com/netboxlabs/diode/diode-server/graph"
)

func insertTestSnapshot(t *testing.T, repo *postgres.GraphRepository, nodeID int64, hash string) graph.Snapshot {
	t.Helper()
	snap, err := repo.InsertSnapshot(context.Background(), graph.InsertSnapshotParams{
		NodeID:       nodeID,
		SnapshotData: json.RawMessage(`{"hash": "` + hash + `"}`),
		DataHash:     hash,
	})
	require.NoError(t, err)
	return snap
}

func recordMetadata(t *testing.T, repo *postgres.GraphRepository, snapshotID int64, metadata string) {
	t.Helper()
	require.NoError(t, repo.RecordSnapshotMetadata(context.Background(), graph.RecordSnapshotMetadataParams{
		SnapshotID: snapshotID,
		Metadata:   json.RawMessage(metadata),
	}))
}

type sightingRow struct {
	Metadata   string
	LastSeenAt time.Time
	Xmin       uint32
}

func sightingRows(t *testing.T, pool *pgxpool.Pool, snapshotID int64) []sightingRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT metadata::text, last_seen_at, xmin::text::bigint
		FROM graph_node_snapshot_sightings WHERE snapshot_id = $1 ORDER BY id`, snapshotID)
	require.NoError(t, err)
	defer rows.Close()
	var out []sightingRow
	for rows.Next() {
		var r sightingRow
		require.NoError(t, rows.Scan(&r.Metadata, &r.LastSeenAt, &r.Xmin))
		out = append(out, r)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestGraphRepository_RecordSnapshotMetadata(t *testing.T) {
	pool := startMigratedPostgres(t)
	repo := postgres.NewGraphRepository(pool)
	ctx := context.Background()

	node := upsertTestNode(t, repo, "dev-1", `{}`)
	snap := insertTestSnapshot(t, repo, node.ID, "h1")

	t.Run("a repeat sighting adds no row and writes nothing", func(t *testing.T) {
		recordMetadata(t, repo, snap.ID, `{"run_id": "run-1", "policy_name": "p"}`)
		before := sightingRows(t, pool, snap.ID)
		require.Len(t, before, 1)

		// Key order does not matter: jsonb stores keys in a canonical order.
		recordMetadata(t, repo, snap.ID, `{"policy_name": "p", "run_id": "run-1"}`)
		assert.Equal(t, before, sightingRows(t, pool, snap.ID))
	})

	t.Run("other metadata adds a row", func(t *testing.T) {
		recordMetadata(t, repo, snap.ID, `{"run_id": "run-2", "policy_name": "p"}`)
		assert.Len(t, sightingRows(t, pool, snap.ID), 2)
	})

	t.Run("a sighting after an hour moves last_seen_at", func(t *testing.T) {
		_, err := pool.Exec(ctx, `
			UPDATE graph_node_snapshot_sightings SET last_seen_at = NOW() - INTERVAL '2 hours'
			WHERE snapshot_id = $1 AND metadata->>'run_id' = 'run-1'`, snap.ID)
		require.NoError(t, err)

		recordMetadata(t, repo, snap.ID, `{"run_id": "run-1", "policy_name": "p"}`)
		rows := sightingRows(t, pool, snap.ID)
		require.Len(t, rows, 2)
		assert.WithinDuration(t, time.Now(), rows[0].LastSeenAt, time.Minute)
	})

	t.Run("nothing goes to the old metadata table", func(t *testing.T) {
		var n int
		require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM graph_node_snapshot_metadata`).Scan(&n))
		assert.Zero(t, n)
	})
}

// Rows written to graph_node_snapshot_metadata before the sightings table
// existed, or by a pod that still runs the earlier code, must stay findable.
func TestGraphRepository_ListNodesBySnapshotMetadataReadsOldRows(t *testing.T) {
	pool := startMigratedPostgres(t)
	repo := postgres.NewGraphRepository(pool)
	ctx := context.Background()

	oldNode := upsertTestNode(t, repo, "dev-old", `{}`)
	oldSnap := insertTestSnapshot(t, repo, oldNode.ID, "old")
	newNode := upsertTestNode(t, repo, "dev-new", `{}`)
	newSnap := insertTestSnapshot(t, repo, newNode.ID, "new")

	// The old table has one row per sighting, so it can hold repeats.
	for range 2 {
		_, err := pool.Exec(ctx, `
			INSERT INTO graph_node_snapshot_metadata (snapshot_id, metadata)
			VALUES ($1, '{"run_id": "run-1"}')`, oldSnap.ID)
		require.NoError(t, err)
	}
	recordMetadata(t, repo, newSnap.ID, `{"run_id": "run-1"}`)
	// The same pair in both tables.
	recordMetadata(t, repo, oldSnap.ID, `{"run_id": "run-1"}`)

	nodes, err := repo.ListNodesBySnapshotMetadata(ctx, graph.ListNodesBySnapshotMetadataParams{
		MetadataFilter: json.RawMessage(`{"run_id": "run-1"}`),
		Limit:          10,
	})
	require.NoError(t, err)
	var ids []string
	for _, n := range nodes {
		ids = append(ids, n.ExternalID)
	}
	assert.ElementsMatch(t, []string{"dev-old", "dev-new"}, ids, "each node once")
}
