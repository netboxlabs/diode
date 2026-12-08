//go:build integration_test

package postgres_test

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

const dropUnusedExternalIDIndexesVersion = 20261208000002

// The migration drops the external_id indexes on changes and change_sets,
// which no query filters on, and keeps the one on ingestion_logs, which the
// deviation and ingestion log lookups by external ID use. Its down step
// recreates the dropped indexes, also over an invalid index left by an
// interrupted concurrent build. The database is migrated only up to the
// version before, so later migrations' down steps never run here.
func TestDropUnusedExternalIDIndexesMigration(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("pgx", startPostgres(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	provider, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS("migrations"))
	require.NoError(t, err)

	externalIDIndexes := func() []string {
		rows, err := db.QueryContext(ctx, `SELECT c.relname FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
			WHERE i.indisvalid
			  AND c.relname IN ('idx_changes_external_id', 'idx_change_sets_external_id', 'idx_ingestion_logs_external_id')
			ORDER BY c.relname`)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var names []string
		for rows.Next() {
			var name string
			require.NoError(t, rows.Scan(&name))
			names = append(names, name)
		}
		require.NoError(t, rows.Err())
		return names
	}
	all := []string{"idx_change_sets_external_id", "idx_changes_external_id", "idx_ingestion_logs_external_id"}
	kept := []string{"idx_ingestion_logs_external_id"}

	_, err = provider.UpTo(ctx, dropUnusedExternalIDIndexesVersion-1)
	require.NoError(t, err)
	require.Equal(t, all, externalIDIndexes())

	_, err = provider.UpTo(ctx, dropUnusedExternalIDIndexesVersion)
	require.NoError(t, err)
	require.Equal(t, kept, externalIDIndexes())

	// A unique build over duplicate keys fails and leaves an invalid index
	// under the name, as an interrupted CREATE INDEX CONCURRENTLY does.
	_, err = db.ExecContext(ctx, `
		INSERT INTO ingestion_logs (id, external_id) OVERRIDING SYSTEM VALUE VALUES (1, 'il');
		INSERT INTO change_sets (id, external_id, ingestion_log_id) OVERRIDING SYSTEM VALUE VALUES (1, 'dup', 1), (2, 'dup', 1);
		INSERT INTO changes (external_id, change_set_id, change_type, object_type, object_primary_value)
		VALUES ('dup', 1, 'create', 'dcim.site', 'a'), ('dup', 1, 'create', 'dcim.site', 'b')`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `CREATE UNIQUE INDEX CONCURRENTLY idx_changes_external_id ON changes (external_id)`)
	require.Error(t, err)
	_, err = db.ExecContext(ctx, `CREATE UNIQUE INDEX CONCURRENTLY idx_change_sets_external_id ON change_sets (external_id)`)
	require.Error(t, err)

	_, err = provider.DownTo(ctx, dropUnusedExternalIDIndexesVersion-1)
	require.NoError(t, err)
	require.Equal(t, all, externalIDIndexes())

	_, err = provider.UpTo(ctx, dropUnusedExternalIDIndexesVersion)
	require.NoError(t, err)
	require.Equal(t, kept, externalIDIndexes())
}
