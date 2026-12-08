//go:build integration_test

package postgres_test

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

const dropUnusedExternalIDIndexesVersion = 20261208000001

// The migration drops the external_id indexes on changes and change_sets,
// which no query filters on, and keeps the one on ingestion_logs, which the
// deviation and ingestion log lookups by external ID use. Its down step
// recreates the dropped indexes.
func TestDropUnusedExternalIDIndexesMigration(t *testing.T) {
	ctx := context.Background()
	pool := startMigratedPostgres(t)
	db := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = db.Close() })

	provider, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS("migrations"))
	require.NoError(t, err)

	externalIDIndexes := func() []string {
		rows, err := pool.Query(ctx, `SELECT indexname FROM pg_indexes
			WHERE indexname IN ('idx_changes_external_id', 'idx_change_sets_external_id', 'idx_ingestion_logs_external_id')
			ORDER BY indexname`)
		require.NoError(t, err)
		defer rows.Close()
		var names []string
		for rows.Next() {
			var name string
			require.NoError(t, rows.Scan(&name))
			names = append(names, name)
		}
		require.NoError(t, rows.Err())
		return names
	}

	require.Equal(t, []string{"idx_ingestion_logs_external_id"}, externalIDIndexes())

	_, err = provider.DownTo(ctx, dropUnusedExternalIDIndexesVersion-1)
	require.NoError(t, err)
	require.Equal(t,
		[]string{"idx_change_sets_external_id", "idx_changes_external_id", "idx_ingestion_logs_external_id"},
		externalIDIndexes())

	_, err = provider.UpTo(ctx, dropUnusedExternalIDIndexesVersion)
	require.NoError(t, err)
	require.Equal(t, []string{"idx_ingestion_logs_external_id"}, externalIDIndexes())
}
