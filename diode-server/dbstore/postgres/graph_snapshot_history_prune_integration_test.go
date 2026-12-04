//go:build integration_test

package postgres_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netboxlabs/diode/diode-server/dbstore/postgres"
	"github.com/netboxlabs/diode/diode-server/graph"
)

func countRows(t *testing.T, pool *pgxpool.Pool, table string) int {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT count(*) FROM `+table).Scan(&n))
	return n
}

// holdPruneLock takes the prune advisory lock in an open transaction, as a
// pruning pod would, until the test ends.
func holdPruneLock(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(2, 0)`)
	require.NoError(t, err)
}

func TestGraphRepository_PruneSnapshotSightings(t *testing.T) {
	pool := startMigratedPostgres(t)
	repo := postgres.NewGraphRepository(pool)
	ctx := context.Background()

	node := upsertTestNode(t, repo, "dev-1", `{}`)
	snap := insertTestSnapshot(t, repo, node.ID, "h1")
	for _, run := range []string{"old-1", "old-2", "old-3", "new-1"} {
		recordMetadata(t, repo, snap.ID, `{"run_id": "`+run+`"}`)
	}
	_, err := pool.Exec(ctx, `
		UPDATE graph_node_snapshot_sightings SET created_at = NOW() - INTERVAL '10 days'
		WHERE metadata->>'run_id' LIKE 'old-%'`)
	require.NoError(t, err)
	cutoff := time.Now().Add(-7 * 24 * time.Hour)

	t.Run("does nothing while another process holds the lock", func(t *testing.T) {
		holdPruneLock(t, pool)
		result, err := repo.PruneSnapshotSightings(ctx, graph.PruneSnapshotSightingsParams{OlderThan: cutoff, BatchSize: 10})
		require.NoError(t, err)
		assert.False(t, result.Locked)
		assert.Equal(t, 4, countRows(t, pool, "graph_node_snapshot_sightings"))
	})

	t.Run("deletes expired rows one batch at a time", func(t *testing.T) {
		result, err := repo.PruneSnapshotSightings(ctx, graph.PruneSnapshotSightingsParams{OlderThan: cutoff, BatchSize: 2})
		require.NoError(t, err)
		assert.Equal(t, graph.PruneSnapshotSightingsResult{Locked: true, Deleted: 2}, result)

		result, err = repo.PruneSnapshotSightings(ctx, graph.PruneSnapshotSightingsParams{OlderThan: cutoff, BatchSize: 2})
		require.NoError(t, err)
		assert.Equal(t, graph.PruneSnapshotSightingsResult{Locked: true, Deleted: 1}, result)

		var runs []string
		rows, err := pool.Query(ctx, `SELECT metadata->>'run_id' FROM graph_node_snapshot_sightings`)
		require.NoError(t, err)
		for rows.Next() {
			var run string
			require.NoError(t, rows.Scan(&run))
			runs = append(runs, run)
		}
		require.NoError(t, rows.Err())
		assert.Equal(t, []string{"new-1"}, runs)
	})

	t.Run("a pruned pair is added again by its next sighting", func(t *testing.T) {
		recordMetadata(t, repo, snap.ID, `{"run_id": "old-1"}`)
		assert.Equal(t, 2, countRows(t, pool, "graph_node_snapshot_sightings"))
	})
}

func TestGraphRepository_EmptyExpiredSnapshotMetadata(t *testing.T) {
	pool := startMigratedPostgres(t)
	repo := postgres.NewGraphRepository(pool)
	ctx := context.Background()

	node := upsertTestNode(t, repo, "dev-1", `{}`)
	snap := insertTestSnapshot(t, repo, node.ID, "h1")
	insertOld := func(age string) {
		t.Helper()
		_, err := pool.Exec(ctx, `
			INSERT INTO graph_node_snapshot_metadata (snapshot_id, metadata, created_at)
			VALUES ($1, '{"run_id": "r"}', NOW() - $2::interval)`, snap.ID, age)
		require.NoError(t, err)
	}
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	empty := func() bool {
		t.Helper()
		emptied, err := repo.EmptyExpiredSnapshotMetadata(ctx, cutoff)
		require.NoError(t, err)
		return emptied
	}

	t.Run("an empty table is left alone", func(t *testing.T) {
		assert.False(t, empty())
	})

	insertOld("10 days")
	insertOld("8 days")

	t.Run("the table is kept while its newest row has not expired", func(t *testing.T) {
		insertOld("1 day")
		assert.False(t, empty())
		assert.Equal(t, 3, countRows(t, pool, "graph_node_snapshot_metadata"))
		_, err := pool.Exec(ctx, `DELETE FROM graph_node_snapshot_metadata WHERE created_at > NOW() - INTERVAL '2 days'`)
		require.NoError(t, err)
	})

	t.Run("nothing happens while another process holds the prune lock", func(t *testing.T) {
		holdPruneLock(t, pool)
		assert.False(t, empty())
		assert.Equal(t, 2, countRows(t, pool, "graph_node_snapshot_metadata"))
	})

	t.Run("a reader that holds the table makes it give up, not wait", func(t *testing.T) {
		tx, err := pool.Begin(ctx)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `SELECT count(*) FROM graph_node_snapshot_history`)
		require.NoError(t, err)

		start := time.Now()
		assert.False(t, empty())
		assert.Less(t, time.Since(start), 10*time.Second)
		require.NoError(t, tx.Rollback(ctx))
		assert.Equal(t, 2, countRows(t, pool, "graph_node_snapshot_metadata"))
	})

	t.Run("the table is emptied when all its rows have expired", func(t *testing.T) {
		assert.True(t, empty())
		assert.Zero(t, countRows(t, pool, "graph_node_snapshot_metadata"))
	})
}
