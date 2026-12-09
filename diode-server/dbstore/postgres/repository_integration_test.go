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
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/reconciler/changeset"
	"github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

// A call that holds a pool connection while it waits for a second one
// deadlocks as soon as the pool has as many such calls as connections. A pool
// of one connection shows that with a single call: the call waits for itself
// until its deadline.
func TestRepository_BulkPersistChangeSetsNeedsOneConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := startMigratedPostgres(t).Config()
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	var ingestionLogID int32
	require.NoError(t, pool.QueryRow(ctx,
		`INSERT INTO ingestion_logs (external_id, object_type, state) VALUES ('log-1', 'dcim.site', $1) RETURNING id`,
		int32(reconcilerpb.State_QUEUED)).Scan(&ingestionLogID))

	results, err := postgres.NewRepository(pool).BulkPersistChangeSets(ctx, []ops.BulkPersistItem{{
		IngestionLogID: ingestionLogID,
		ChangeSet: changeset.ChangeSet{
			ID: "change-set-1",
			Changes: []changeset.Change{{
				ID:                 "change-1",
				ChangeType:         "create",
				ObjectType:         "dcim.site",
				ObjectPrimaryValue: "site-1",
				Before:             json.RawMessage(`null`),
				After:              json.RawMessage(`{"name": "site-1"}`),
			}},
		},
		NewState: reconcilerpb.State_OPEN,
	}}, 5)
	require.NoError(t, err)

	require.Len(t, results, 1)
	require.NotNil(t, results[0].ChangeSetID)
	var changes int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM changes WHERE change_set_id = $1`, *results[0].ChangeSetID).Scan(&changes))
	assert.Equal(t, 1, changes)
}
