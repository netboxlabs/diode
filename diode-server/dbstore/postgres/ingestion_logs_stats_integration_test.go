//go:build integration_test

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netboxlabs/diode/diode-server/dbstore/postgres"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/reconciler/changeset"
	"github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

func statsTestLog(name, objectType string, ingestionTs int64) *reconcilerpb.IngestionLog {
	return &reconcilerpb.IngestionLog{
		Id:                 uuid.NewString(),
		ObjectType:         objectType,
		State:              reconcilerpb.State_QUEUED,
		RequestId:          "req-" + name,
		IngestionTs:        ingestionTs,
		SourceTs:           ingestionTs - 1,
		ProducerAppName:    "stats-test",
		ProducerAppVersion: "1.0.0",
		SdkName:            "sdk",
		SdkVersion:         "0.0.1",
		Entity: &diodepb.Entity{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{
			Name: name,
			Slug: name,
		}}},
	}
}

// cancelBegin cancels every `begin` statement, as a caller's deadline that
// runs out just as a transaction starts would.
type cancelBegin struct{}

func (cancelBegin) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if data.SQL != "begin" {
		return ctx
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	return cancelled
}

func (cancelBegin) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// statsRow is the part of an ingestion log that ingestion_logs_stats holds.
type statsRow struct {
	State             int32
	ObjectType        string
	IngestionTs       int64
	DuplicateCount    int32
	RequeuedFromState *int32
}

func readStatsRow(t *testing.T, pool *pgxpool.Pool, id int32) statsRow {
	t.Helper()
	var r statsRow
	err := pool.QueryRow(context.Background(),
		`SELECT state, object_type, ingestion_ts, duplicate_count, requeued_from_state
		 FROM ingestion_logs_stats WHERE ingestion_log_id = $1`, id).
		Scan(&r.State, &r.ObjectType, &r.IngestionTs, &r.DuplicateCount, &r.RequeuedFromState)
	require.NoError(t, err, "stats row for ingestion log %d", id)
	return r
}

// tableCounts returns the row counts of ingestion_logs and ingestion_logs_stats.
func tableCounts(t *testing.T, pool *pgxpool.Pool) (logs, stats int) {
	t.Helper()
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT (SELECT count(*) FROM ingestion_logs), (SELECT count(*) FROM ingestion_logs_stats)`).Scan(&logs, &stats))
	return logs, stats
}

// assertCountsMatchExact folds the counter log, as the reconciler's ticker
// does, then checks the (state, object_type) counter table against an exact
// GROUP BY over the stats rows.
func assertCountsMatchExact(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	_, err := pool.Exec(context.Background(), "SELECT fold_ingestion_log_state_object_type_counts_log()")
	require.NoError(t, err)
	var mismatches int
	require.NoError(t, pool.QueryRow(context.Background(), `
		SELECT count(*) FROM (
		    SELECT state, coalesce(object_type, '') AS object_type, count(*) AS n
		    FROM ingestion_logs_stats WHERE state IS NOT NULL GROUP BY 1, 2
		) exact
		FULL JOIN (SELECT * FROM ingestion_log_state_object_type_counts WHERE n <> 0) c
		    USING (state, object_type)
		WHERE coalesce(exact.n, 0) <> coalesce(c.n, 0)`).Scan(&mismatches))
	assert.Zero(t, mismatches, "counter table disagrees with the stats rows")
}

// assertColumnsInStep checks that every ingestion log has a stats row and
// that the columns pods of the previous release read on ingestion_logs equal
// the ones in ingestion_logs_stats.
func assertColumnsInStep(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	var n int
	require.NoError(t, pool.QueryRow(context.Background(), `
		SELECT count(*)
		FROM ingestion_logs il
		FULL JOIN ingestion_logs_stats s ON s.ingestion_log_id = il.id
		WHERE il.id IS NULL OR s.ingestion_log_id IS NULL
		   OR row(il.state, il.error::text, il.requeued_from_state, il.duplicate_count, il.last_seen, il.updated_at, il.object_type, il.ingestion_ts)
		      IS DISTINCT FROM
		      row(s.state, s.error::text, s.requeued_from_state, s.duplicate_count, s.last_seen, s.updated_at, s.object_type, s.ingestion_ts)`).Scan(&n))
	assert.Zero(t, n, "ingestion logs whose stats row differs from them, or that have none")
}

func TestIngestionLogsStatsSplit(t *testing.T) {
	ctx := context.Background()
	pool := startMigratedPostgres(t)
	repo := postgres.NewRepository(pool)
	reset := func(t *testing.T) {
		t.Helper()
		_, err := pool.Exec(ctx, `TRUNCATE ingestion_logs, ingestion_log_state_object_type_counts, ingestion_log_state_object_type_counts_log RESTART IDENTITY CASCADE`)
		require.NoError(t, err)
	}

	t.Run("every insert path writes a stats row with the immutable copies", func(t *testing.T) {
		reset(t)

		single := statsTestLog("site-single", "dcim.site", 1001)
		singleID, err := repo.CreateIngestionLog(ctx, single, nil, "hash-single")
		require.NoError(t, err)

		inTx := []*reconcilerpb.IngestionLog{statsTestLog("site-tx-a", "dcim.site", 1002), statsTestLog("site-tx-b", "dcim.device", 1003)}
		var txIDs map[string]int32
		err = repo.WithDedupLocks(ctx, []string{"hash-tx-a", "hash-tx-b"}, func(dr ops.DedupRepository) error {
			var err error
			txIDs, err = dr.BulkCreateIngestionLogs(ctx, inTx, nil, []string{"hash-tx-a", "hash-tx-b"})
			return err
		})
		require.NoError(t, err)

		pooled := statsTestLog("site-pool", "dcim.site", 1004)
		poolIDs, err := repo.BulkCreateIngestionLogs(ctx, []*reconcilerpb.IngestionLog{pooled}, nil, []string{"hash-pool"})
		require.NoError(t, err)

		assert.Equal(t, statsRow{State: 1, ObjectType: "dcim.site", IngestionTs: 1001}, readStatsRow(t, pool, *singleID))
		assert.Equal(t, statsRow{State: 1, ObjectType: "dcim.site", IngestionTs: 1002}, readStatsRow(t, pool, txIDs[inTx[0].Id]))
		assert.Equal(t, statsRow{State: 1, ObjectType: "dcim.device", IngestionTs: 1003}, readStatsRow(t, pool, txIDs[inTx[1].Id]))
		assert.Equal(t, statsRow{State: 1, ObjectType: "dcim.site", IngestionTs: 1004}, readStatsRow(t, pool, poolIDs[pooled.Id]))

		drift, err := repo.BulkCreateDriftDeviations(ctx, []ops.DriftDeviationItem{{
			PriorIngestionLogID: *singleID,
			NewExternalID:       uuid.NewString(),
			NewState:            reconcilerpb.State_OPEN,
			ChangeSet:           changeset.ChangeSet{ID: uuid.NewString()},
		}})
		require.NoError(t, err)
		require.Len(t, drift, 1)
		var cloneTs int64
		require.NoError(t, pool.QueryRow(ctx, "SELECT ingestion_ts FROM ingestion_logs WHERE id = $1", drift[0].NewIngestionLogID).Scan(&cloneTs))
		assert.Equal(t, statsRow{State: 2, ObjectType: "dcim.site", IngestionTs: cloneTs}, readStatsRow(t, pool, drift[0].NewIngestionLogID))

		logs, stats := tableCounts(t, pool)
		assert.Equal(t, 5, logs, "single + two in a transaction + one pooled + the drift clone")
		assert.Equal(t, 5, stats)
		assertCountsMatchExact(t, pool)
	})

	t.Run("a bulk create that fails leaves no log and no stats row", func(t *testing.T) {
		// A constraint that only one table carries fails that table's COPY.
		// Nothing of the call may stay in either table, and the caller sees
		// the constraint that rejected the row, not a later error of the
		// aborted transaction.
		for _, table := range []string{"ingestion_logs", "ingestion_logs_stats"} {
			t.Run("rejected by "+table, func(t *testing.T) {
				reset(t)
				_, err := pool.Exec(ctx, fmt.Sprintf(`ALTER TABLE %s ADD CONSTRAINT reject_test_row CHECK (ingestion_ts <> 1103)`, table))
				require.NoError(t, err)
				t.Cleanup(func() {
					_, err := pool.Exec(ctx, fmt.Sprintf(`ALTER TABLE %s DROP CONSTRAINT reject_test_row`, table))
					require.NoError(t, err)
				})
				assertRejected := func(t *testing.T, err error) {
					t.Helper()
					var pgErr *pgconn.PgError
					require.ErrorAs(t, err, &pgErr)
					assert.Equal(t, "23514", pgErr.Code, "check_violation")
					assert.Equal(t, table, pgErr.TableName)
					assert.Equal(t, "reject_test_row", pgErr.ConstraintName)
					logs, stats := tableCounts(t, pool)
					assert.Zero(t, logs, "the ingestion_logs rows go with the failed call")
					assert.Zero(t, stats, "the stats rows go with the failed call")
				}

				_, err = repo.BulkCreateIngestionLogs(ctx, []*reconcilerpb.IngestionLog{statsTestLog("site-late", "dcim.site", 1103)}, nil, []string{"hash-late"})
				assertRejected(t, err)

				// The same failure inside a caller's transaction leaves the rollback to the caller.
				err = repo.WithDedupLocks(ctx, []string{"hash-late"}, func(dr ops.DedupRepository) error {
					_, err := dr.BulkCreateIngestionLogs(ctx, []*reconcilerpb.IngestionLog{statsTestLog("site-late", "dcim.site", 1103)}, nil, []string{"hash-late"})
					return err
				})
				assertRejected(t, err)
			})
		}
	})

	t.Run("a bulk create inside a caller's transaction rolls back with it", func(t *testing.T) {
		reset(t)

		callerFailed := errors.New("the caller failed after the bulk create")
		err := repo.WithDedupLocks(ctx, []string{"hash-caller"}, func(dr ops.DedupRepository) error {
			ids, err := dr.BulkCreateIngestionLogs(ctx, []*reconcilerpb.IngestionLog{statsTestLog("site-caller", "dcim.site", 1201)}, nil, []string{"hash-caller"})
			require.NoError(t, err)
			require.Len(t, ids, 1)
			return callerFailed
		})
		require.ErrorIs(t, err, callerFailed)
		logs, stats := tableCounts(t, pool)
		assert.Zero(t, logs, "the caller's rollback takes the ingestion_logs rows")
		assert.Zero(t, stats, "the caller's rollback takes the stats rows")
	})

	t.Run("a bulk create rejected at commit leaves no log and no stats row", func(t *testing.T) {
		reset(t)

		// A deferred constraint trigger fails the transaction at COMMIT, after
		// both COPYs succeeded.
		_, err := pool.Exec(ctx, `CREATE FUNCTION reject_at_commit() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'rejected at commit'; END $$`)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `CREATE CONSTRAINT TRIGGER reject_at_commit AFTER INSERT ON ingestion_logs_stats
			DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.ingestion_ts = 1203)
			EXECUTE FUNCTION reject_at_commit()`)
		require.NoError(t, err)
		t.Cleanup(func() {
			_, err := pool.Exec(ctx, `DROP TRIGGER reject_at_commit ON ingestion_logs_stats`)
			require.NoError(t, err)
			_, err = pool.Exec(ctx, `DROP FUNCTION reject_at_commit()`)
			require.NoError(t, err)
		})

		ids, err := repo.BulkCreateIngestionLogs(ctx, []*reconcilerpb.IngestionLog{statsTestLog("site-commit", "dcim.site", 1203)}, nil, []string{"hash-commit"})
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		assert.Equal(t, "rejected at commit", pgErr.Message)
		assert.ErrorContains(t, err, "failed to commit transaction")
		assert.Nil(t, ids)
		logs, stats := tableCounts(t, pool)
		assert.Zero(t, logs)
		assert.Zero(t, stats)
	})

	t.Run("a bulk create whose transaction cannot start leaves no log and no stats row", func(t *testing.T) {
		reset(t)

		cfg := pool.Config()
		cfg.ConnConfig.Tracer = cancelBegin{}
		cancelling, err := pgxpool.NewWithConfig(ctx, cfg)
		require.NoError(t, err)
		t.Cleanup(cancelling.Close)

		ids, err := postgres.NewRepository(cancelling).BulkCreateIngestionLogs(ctx,
			[]*reconcilerpb.IngestionLog{statsTestLog("site-no-tx", "dcim.site", 1301)}, nil, []string{"hash-no-tx"})
		require.ErrorIs(t, err, context.Canceled)
		assert.ErrorContains(t, err, "failed to start transaction")
		assert.Nil(t, ids)
		logs, stats := tableCounts(t, pool)
		assert.Zero(t, logs)
		assert.Zero(t, stats)
	})

	t.Run("a full lifecycle keeps the ingestion_logs columns in step", func(t *testing.T) {
		reset(t)

		log := statsTestLog("site-cycle", "dcim.site", 2001)
		ids, err := repo.BulkCreateIngestionLogs(ctx, []*reconcilerpb.IngestionLog{log}, [][]byte{[]byte(`{"k": "v"}`)}, []string{"hash-cycle"})
		require.NoError(t, err)
		id := ids[log.Id]

		claimed, err := repo.ClaimQueuedIngestionLogs(ctx, 10)
		require.NoError(t, err)
		require.Len(t, claimed, 1)
		assert.Equal(t, id, claimed[0].ID)
		assert.Equal(t, log.Id, claimed[0].IngestionLog.GetId())
		assert.Equal(t, reconcilerpb.State_OPEN, claimed[0].IngestionLog.GetState())
		assert.Equal(t, "dcim.site", claimed[0].IngestionLog.GetObjectType())
		assert.Equal(t, "req-site-cycle", claimed[0].IngestionLog.GetRequestId())
		assert.Equal(t, int64(2001), claimed[0].IngestionLog.GetIngestionTs())
		assert.Equal(t, int64(2000), claimed[0].IngestionLog.GetSourceTs())
		assert.Equal(t, "stats-test", claimed[0].IngestionLog.GetProducerAppName())
		assert.Equal(t, "1.0.0", claimed[0].IngestionLog.GetProducerAppVersion())
		assert.Equal(t, "sdk", claimed[0].IngestionLog.GetSdkName())
		assert.Equal(t, "0.0.1", claimed[0].IngestionLog.GetSdkVersion())
		assert.Equal(t, "site-cycle", claimed[0].IngestionLog.GetEntity().GetSite().GetName())
		var sourceMetadata string
		require.NoError(t, pool.QueryRow(ctx, "SELECT source_metadata->>'k' FROM v_ingestion_logs WHERE id = $1", id).Scan(&sourceMetadata))
		assert.Equal(t, "v", sourceMetadata)
		assert.Equal(t, reconcilerpb.State_STATE_UNSPECIFIED, claimed[0].RequeuedFromState)

		_, err = repo.BulkPersistChangeSets(ctx, []ops.BulkPersistItem{{IngestionLogID: id, ChangeSet: changeset.ChangeSet{ID: uuid.NewString()}, NewState: reconcilerpb.State_NO_CHANGES}}, 0)
		require.NoError(t, err)

		requeued, err := repo.BulkMarkDuplicates(ctx, map[int32]int32{id: 2})
		require.NoError(t, err)
		assert.True(t, requeued[id])
		_, got, err := repo.RetrieveIngestionLogByExternalID(ctx, log.Id)
		require.NoError(t, err)
		assert.Equal(t, reconcilerpb.State_QUEUED, got.GetState())
		five := int32(5)
		assert.Equal(t, statsRow{State: 1, ObjectType: "dcim.site", IngestionTs: 2001, DuplicateCount: 2, RequeuedFromState: &five}, readStatsRow(t, pool, id))

		priorID, prior, err := repo.FindPriorIngestionLogByEntityHash(ctx, "hash-cycle")
		require.NoError(t, err)
		require.NotNil(t, priorID)
		assert.Equal(t, id, *priorID)
		assert.Equal(t, reconcilerpb.State_QUEUED, prior.GetState())

		applying, err := repo.ClaimQueuedForAutoApply(ctx, 10)
		require.NoError(t, err)
		require.Len(t, applying, 1)
		assert.Equal(t, id, applying[0].ID)
		assert.Equal(t, log.Id, applying[0].IngestionLog.GetId())
		assert.Equal(t, reconcilerpb.State_APPLYING, applying[0].IngestionLog.GetState())
		assert.Equal(t, "site-cycle", applying[0].IngestionLog.GetEntity().GetSite().GetName())
		assert.Equal(t, reconcilerpb.State_NO_CHANGES, applying[0].RequeuedFromState)
		require.NoError(t, repo.ResetApplyingIngestionLogs(ctx))

		claimed, err = repo.ClaimQueuedIngestionLogs(ctx, 10)
		require.NoError(t, err)
		require.Len(t, claimed, 1)
		assert.Equal(t, reconcilerpb.State_NO_CHANGES, claimed[0].RequeuedFromState)

		var before, after string
		require.NoError(t, pool.QueryRow(ctx, "SELECT updated_at::text FROM v_ingestion_logs WHERE id = $1", id).Scan(&before))
		require.NoError(t, repo.UpdateIngestionLogStateWithError(ctx, id, reconcilerpb.State_FAILED, errors.New("boom")))
		var state int32
		var hasError bool
		require.NoError(t, pool.QueryRow(ctx, "SELECT state, error IS NOT NULL, updated_at::text FROM v_ingestion_logs WHERE id = $1", id).Scan(&state, &hasError, &after))
		assert.Equal(t, int32(4), state)
		assert.True(t, hasError)
		assert.NotEqual(t, before, after, "updated_at moves on a stats update")

		counts, err := repo.CountIngestionLogsPerState(ctx)
		require.NoError(t, err)
		assert.Equal(t, map[reconcilerpb.State]int32{reconcilerpb.State_FAILED: 1}, counts)

		assertColumnsInStep(t, pool)
		assertCountsMatchExact(t, pool)
	})

	t.Run("a claim takes the oldest queued logs and leaves the rest queued", func(t *testing.T) {
		reset(t)

		logs := []*reconcilerpb.IngestionLog{
			statsTestLog("site-1", "dcim.site", 3001),
			statsTestLog("site-2", "dcim.site", 3002),
			statsTestLog("site-3", "dcim.site", 3003),
		}
		ids, err := repo.BulkCreateIngestionLogs(ctx, logs, nil, []string{"h1", "h2", "h3"})
		require.NoError(t, err)

		claimed, err := repo.ClaimQueuedIngestionLogs(ctx, 2)
		require.NoError(t, err)
		require.Len(t, claimed, 2)
		assert.ElementsMatch(t, []int32{ids[logs[0].Id], ids[logs[1].Id]}, []int32{claimed[0].ID, claimed[1].ID})

		applying, err := repo.ClaimQueuedForAutoApply(ctx, 2)
		require.NoError(t, err)
		require.Len(t, applying, 1)
		assert.Equal(t, ids[logs[2].Id], applying[0].ID)
		assert.Equal(t, "site-3", applying[0].IngestionLog.GetEntity().GetSite().GetName())
		assertCountsMatchExact(t, pool)
	})

	t.Run("a claim returns the error a queued log carries", func(t *testing.T) {
		reset(t)

		logs := []*reconcilerpb.IngestionLog{
			statsTestLog("site-err-1", "dcim.site", 3101),
			statsTestLog("site-err-2", "dcim.site", 3102),
		}
		ids, err := repo.BulkCreateIngestionLogs(ctx, logs, nil, []string{"h1", "h2"})
		require.NoError(t, err)
		for _, log := range logs {
			require.NoError(t, repo.UpdateIngestionLogStateWithError(ctx, ids[log.Id], reconcilerpb.State_QUEUED,
				&changeset.Error{Message: "netbox rejected " + log.Id}))
		}

		claimed, err := repo.ClaimQueuedIngestionLogs(ctx, 1)
		require.NoError(t, err)
		require.Len(t, claimed, 1)
		assert.Equal(t, "netbox rejected "+logs[0].Id, claimed[0].IngestionLog.GetError().GetMessage())

		applying, err := repo.ClaimQueuedForAutoApply(ctx, 1)
		require.NoError(t, err)
		require.Len(t, applying, 1)
		assert.Equal(t, "netbox rejected "+logs[1].Id, applying[0].IngestionLog.GetError().GetMessage())
	})

	t.Run("deleting an ingestion log cascades to its stats row and the counters", func(t *testing.T) {
		reset(t)

		logs := []*reconcilerpb.IngestionLog{
			statsTestLog("site-1", "dcim.site", 4001),
			statsTestLog("site-2", "dcim.site", 4002),
			statsTestLog("device-1", "dcim.device", 4003),
		}
		ids, err := repo.BulkCreateIngestionLogs(ctx, logs, nil, []string{"h1", "h2", "h3"})
		require.NoError(t, err)
		_, err = repo.ClaimQueuedIngestionLogs(ctx, 1)
		require.NoError(t, err)
		assertCountsMatchExact(t, pool)

		_, err = pool.Exec(ctx, "DELETE FROM ingestion_logs WHERE id = $1", ids[logs[2].Id])
		require.NoError(t, err)
		logCount, statsCount := tableCounts(t, pool)
		assert.Equal(t, 2, logCount)
		assert.Equal(t, 2, statsCount)
		assertCountsMatchExact(t, pool)

		_, err = pool.Exec(ctx, "SELECT rebuild_ingestion_log_state_object_type_counts()")
		require.NoError(t, err)
		assertCountsMatchExact(t, pool)
	})
}

// Statements of the previous release, as its queries have them. Its pods run
// them against the split schema until the rollout replaces them.
const (
	prevCreateIngestionLog = `INSERT INTO ingestion_logs (external_id, object_type, state, request_id, ingestion_ts, source_ts, producer_app_name,
                            producer_app_version, sdk_name, sdk_version, entity, source_metadata, entity_hash)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
RETURNING id`
	prevUpdateIngestionLogStateWithError = `UPDATE ingestion_logs
SET state = $2,
    error = $3,
    requeued_from_state = NULL
WHERE id = $1`
	prevClaimQueuedIngestionLogs = `UPDATE ingestion_logs
SET state = 2
WHERE id IN (
    SELECT id FROM ingestion_logs
    WHERE state = 1
    ORDER BY id
    LIMIT $1
    FOR UPDATE SKIP LOCKED
)
RETURNING id`
	prevBulkMarkDuplicates = `UPDATE ingestion_logs il
SET duplicate_count = il.duplicate_count + bulk.increment,
    last_seen = CURRENT_TIMESTAMP,
    state = CASE WHEN locked.prev_state IN (3, 4, 5) THEN 1 ELSE il.state END,
    error = CASE WHEN locked.prev_state IN (3, 4, 5) THEN NULL ELSE il.error END,
    requeued_from_state = CASE WHEN locked.prev_state IN (3, 4, 5) THEN locked.prev_state ELSE il.requeued_from_state END
FROM (
    SELECT id, state AS prev_state
    FROM ingestion_logs
    WHERE id = ANY($1::int4[])
    ORDER BY id
    FOR UPDATE
) locked
JOIN (
    SELECT unnest($1::int4[]) AS id,
           unnest($2::int4[]) AS increment
) bulk ON bulk.id = locked.id
WHERE il.id = locked.id
RETURNING il.id, (locked.prev_state IN (3, 4, 5))::bool AS requeued`
)

func TestIngestionLogsStatsPreviousReleaseKeepsWorking(t *testing.T) {
	ctx := context.Background()
	pool := startMigratedPostgres(t)
	repo := postgres.NewRepository(pool)
	reset := func(t *testing.T) {
		t.Helper()
		_, err := pool.Exec(ctx, `TRUNCATE ingestion_logs, ingestion_log_state_object_type_counts, ingestion_log_state_object_type_counts_log RESTART IDENTITY CASCADE`)
		require.NoError(t, err)
	}
	prevCreate := func(t *testing.T, name string, state int32) int32 {
		t.Helper()
		var id int32
		require.NoError(t, pool.QueryRow(ctx, prevCreateIngestionLog,
			"ext-"+name, "dcim.site", state, "req-"+name, int64(5000), int64(4999), "prev", "1.0", "sdk", "0.1",
			[]byte(`{"site": {"name": "`+name+`"}}`), []byte(`{}`), "hash-"+name).Scan(&id))
		return id
	}

	t.Run("a log the previous release creates reads back and is claimed through the split", func(t *testing.T) {
		reset(t)
		id := prevCreate(t, "prev-create", 1)

		_, got, err := repo.RetrieveIngestionLogByExternalID(ctx, "ext-prev-create")
		require.NoError(t, err)
		assert.Equal(t, reconcilerpb.State_QUEUED, got.GetState())
		assert.Equal(t, "prev-create", got.GetEntity().GetSite().GetName())

		claimed, err := repo.ClaimQueuedIngestionLogs(ctx, 10)
		require.NoError(t, err)
		require.Len(t, claimed, 1)
		assert.Equal(t, id, claimed[0].ID)
		var prevState int32
		require.NoError(t, pool.QueryRow(ctx, `SELECT state FROM ingestion_logs WHERE id = $1`, id).Scan(&prevState))
		assert.Equal(t, int32(2), prevState, "the previous release reads the claim on ingestion_logs")
		assertColumnsInStep(t, pool)
		assertCountsMatchExact(t, pool)
	})

	t.Run("a log the new release creates is claimed and failed by the previous release", func(t *testing.T) {
		reset(t)
		log := statsTestLog("new-create", "dcim.site", 6001)
		ids, err := repo.BulkCreateIngestionLogs(ctx, []*reconcilerpb.IngestionLog{log}, nil, []string{"hash-new-create"})
		require.NoError(t, err)
		id := ids[log.Id]
		single, err := repo.CreateIngestionLog(ctx, statsTestLog("new-single", "dcim.device", 6002), nil, "hash-new-single")
		require.NoError(t, err)

		rows, err := pool.Query(ctx, prevClaimQueuedIngestionLogs, 10)
		require.NoError(t, err)
		claimedIDs, err := pgx.CollectRows(rows, pgx.RowTo[int32])
		require.NoError(t, err)
		assert.ElementsMatch(t, []int32{id, *single}, claimedIDs)
		assert.Equal(t, int32(2), readStatsRow(t, pool, id).State)

		_, err = pool.Exec(ctx, prevUpdateIngestionLogStateWithError, id, 4, []byte(`{"message": "boom"}`))
		require.NoError(t, err)
		_, got, err := repo.RetrieveIngestionLogByExternalID(ctx, log.Id)
		require.NoError(t, err)
		assert.Equal(t, reconcilerpb.State_FAILED, got.GetState())

		var requeued bool
		require.NoError(t, pool.QueryRow(ctx, prevBulkMarkDuplicates, []int32{id}, []int32{3}).Scan(&id, &requeued))
		assert.True(t, requeued)
		four := int32(4)
		assert.Equal(t, statsRow{State: 1, ObjectType: "dcim.site", IngestionTs: 6001, DuplicateCount: 3, RequeuedFromState: &four}, readStatsRow(t, pool, id))
		assertColumnsInStep(t, pool)
		assertCountsMatchExact(t, pool)
	})

	t.Run("the previous release reads what the new release writes", func(t *testing.T) {
		reset(t)
		id := prevCreate(t, "prev-read", 3)

		requeued, err := repo.BulkMarkDuplicates(ctx, map[int32]int32{id: 2})
		require.NoError(t, err)
		assert.True(t, requeued[id])
		var state, duplicates int32
		var from *int32
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT state, duplicate_count, requeued_from_state FROM ingestion_logs WHERE id = $1`, id).Scan(&state, &duplicates, &from))
		assert.Equal(t, int32(1), state)
		assert.Equal(t, int32(2), duplicates)
		require.NotNil(t, from)
		assert.Equal(t, int32(3), *from)

		require.NoError(t, repo.UpdateIngestionLogStateWithError(ctx, id, reconcilerpb.State_FAILED, errors.New("boom")))
		var hasError bool
		require.NoError(t, pool.QueryRow(ctx, `SELECT state, error IS NOT NULL FROM ingestion_logs WHERE id = $1`, id).Scan(&state, &hasError))
		assert.Equal(t, int32(4), state)
		assert.True(t, hasError)
		assertColumnsInStep(t, pool)
		assertCountsMatchExact(t, pool)
	})

	t.Run("a bulk copy and a delete by the previous release reach the stats rows", func(t *testing.T) {
		reset(t)
		copied, err := pool.CopyFrom(ctx, pgx.Identifier{"ingestion_logs"},
			[]string{"id", "external_id", "object_type", "state", "request_id", "ingestion_ts", "entity", "entity_hash"},
			pgx.CopyFromRows([][]any{
				{int32(901), "ext-copy-1", "dcim.site", int32(1), "req-copy", int64(7001), []byte(`{}`), "hash-copy-1"},
				{int32(902), "ext-copy-2", "dcim.device", int32(5), "req-copy", int64(7002), []byte(`{}`), "hash-copy-2"},
			}))
		require.NoError(t, err)
		require.Equal(t, int64(2), copied)
		assert.Equal(t, statsRow{State: 5, ObjectType: "dcim.device", IngestionTs: 7002}, readStatsRow(t, pool, 902))
		assertColumnsInStep(t, pool)
		assertCountsMatchExact(t, pool)

		_, err = pool.Exec(ctx, `DELETE FROM ingestion_logs WHERE id = $1`, 902)
		require.NoError(t, err)
		logs, stats := tableCounts(t, pool)
		assert.Equal(t, 1, logs)
		assert.Equal(t, 1, stats)
		assertColumnsInStep(t, pool)
		assertCountsMatchExact(t, pool)
	})
}

// The upgrade test builds the old schema up to the last migration before the
// split, the counter log, loads rows in the old shape, then applies the split
// in two steps.
const (
	lastVersionBeforeSplit = 20261208000003
	backfillVersion        = 20261214000001
)

// Every pre-split column, read in a form that compares exactly across the
// old table and the view.
const ingestionLogSnapshotColumns = `id, external_id, object_type, state, request_id, ingestion_ts, source_ts,
	producer_app_name, producer_app_version, sdk_name, sdk_version, entity::text, error::text,
	source_metadata::text, created_at, updated_at, entity_hash, last_seen, duplicate_count,
	requeued_from_state`

func snapshotIngestionLogs(t *testing.T, pool *pgxpool.Pool, from string) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(),
		fmt.Sprintf("SELECT md5(row(%s)::text) FROM %s ORDER BY id", ingestionLogSnapshotColumns, from))
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		out = append(out, s)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestIngestionLogsStatsUpgradeKeepsData(t *testing.T) {
	ctx := context.Background()
	pool := startMigratedPostgres(t)

	db := stdlib.OpenDBFromPool(pool)
	defer func() { _ = db.Close() }()
	provider, err := goose.NewProvider(goose.DialectPostgres, db, os.DirFS("migrations"))
	require.NoError(t, err)
	_, err = provider.DownTo(ctx, lastVersionBeforeSplit)
	require.NoError(t, err)

	// 20,000 rows in the old shape, spread over four backfill batches, every
	// moved column set to a varied value. Ids 5,001 to 20,000 are deleted, so
	// one whole backfill batch finds no row.
	_, err = pool.Exec(ctx, `
		INSERT INTO ingestion_logs (external_id, object_type, state, request_id, ingestion_ts, source_ts,
		    producer_app_name, producer_app_version, sdk_name, sdk_version, entity, error, source_metadata,
		    created_at, updated_at, entity_hash, last_seen, duplicate_count, requeued_from_state)
		SELECT 'ext-' || g, CASE WHEN g % 3 = 0 THEN 'dcim.device' ELSE 'dcim.site' END, 1 + g % 8,
		       'req-' || g, 1000000 + g, 999999 + g, 'app', '1.0', 'sdk', '0.1',
		       jsonb_build_object('site', jsonb_build_object('name', 'site-' || g)),
		       CASE WHEN g % 11 = 0 THEN jsonb_build_object('message', 'err ' || g) END,
		       CASE WHEN g % 13 = 0 THEN '{"k": 1}'::jsonb END,
		       timestamptz '2026-01-01' + g * interval '1 second',
		       timestamptz '2026-02-01' + g * interval '1 second', 'hash-' || g,
		       timestamptz '2026-03-01' + g * interval '1 second', g % 7,
		       CASE WHEN g % 5 = 0 THEN 3 + g % 3 END
		FROM generate_series(1, 35000) g`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `DELETE FROM ingestion_logs WHERE id > 5000 AND id <= 20000`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `
		WITH cs AS (INSERT INTO change_sets (external_id, ingestion_log_id)
		            SELECT 'cs-' || id, id FROM ingestion_logs WHERE id % 1000 = 0 RETURNING id)
		INSERT INTO changes (external_id, change_set_id, change_type, object_type, object_primary_value, sequence_number)
		SELECT 'c-' || id, id, 'create', 'dcim.site', 'site', 1 FROM cs`)
	require.NoError(t, err)

	// The backfill alone, then writes in the old shape, as pods of the
	// previous release make them: a new row, two updates of a copied row and a
	// delete of a copied row.
	_, err = provider.UpTo(ctx, backfillVersion)
	require.NoError(t, err)
	var backfilled int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM ingestion_logs_stats`).Scan(&backfilled))
	require.Equal(t, 20000, backfilled, "the backfill copies every row")
	lateWrites := func(suffix string, updateID, deleteID int) {
		t.Helper()
		_, err := pool.Exec(ctx, `INSERT INTO ingestion_logs (external_id, object_type, state, entity) VALUES ('ext-late-' || $1, 'dcim.site', 1, '{}')`, suffix)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `UPDATE ingestion_logs SET state = 6 WHERE id = $1`, updateID)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `UPDATE ingestion_logs SET duplicate_count = 99, error = '{"message": "late"}' WHERE id = $1`, updateID)
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `DELETE FROM ingestion_logs WHERE id = $1`, deleteID)
		require.NoError(t, err)
	}

	// The trigger copies each write as it happens.
	lateWrites("online", 42, 43)
	assertColumnsInStep(t, pool)

	// A backfill that stopped part-way has no goose record and runs again. It
	// copies the rows the first run did not reach.
	_, err = pool.Exec(ctx, `DELETE FROM ingestion_logs_stats WHERE ingestion_log_id > 25000`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `DELETE FROM goose_db_version WHERE version_id = $1`, backfillVersion)
	require.NoError(t, err)
	lateWrites("rerun", 40, 41)
	_, err = provider.UpTo(ctx, backfillVersion)
	require.NoError(t, err)
	assertColumnsInStep(t, pool)

	before := snapshotIngestionLogs(t, pool, "ingestion_logs")
	require.Len(t, before, 20000)
	deviationsBefore := snapshotDeviations(t, pool)
	require.Len(t, deviationsBefore, 20000)

	_, err = provider.Up(ctx)
	require.NoError(t, err)

	assert.Equal(t, before, snapshotIngestionLogs(t, pool, "v_ingestion_logs"), "the split must keep every value")
	assert.Equal(t, before, snapshotIngestionLogs(t, pool, "ingestion_logs"), "the previous release still reads every value")
	assert.Equal(t, deviationsBefore, snapshotDeviations(t, pool), "v_deviations must read the same after the split")
	assertColumnsInStep(t, pool)
	assertCountsMatchExact(t, pool)
	var rebuildEmptiesLog bool
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT prosrc LIKE '%DELETE FROM ingestion_log_state_object_type_counts_log%'
		FROM pg_proc WHERE proname = 'rebuild_ingestion_log_state_object_type_counts'`).Scan(&rebuildEmptiesLog))
	assert.True(t, rebuildEmptiesLog, "the split keeps the counter-log rebuild")
	var validated bool
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT convalidated FROM pg_constraint WHERE conname = 'ingestion_logs_stats_ingestion_log_id_fkey'`).Scan(&validated))
	assert.True(t, validated, "the foreign key is validated")

	// Down restores the old shape with the same values.
	_, err = provider.DownTo(ctx, lastVersionBeforeSplit)
	require.NoError(t, err)
	assert.Equal(t, before, snapshotIngestionLogs(t, pool, "ingestion_logs"), "down must restore every value")
	assert.Equal(t, deviationsBefore, snapshotDeviations(t, pool))
}

func snapshotDeviations(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT md5(row(id, external_id, object_type, state, request_id, ingestion_ts, source_ts, producer_app_name,
		               producer_app_version, sdk_name, sdk_version, entity::text, error::text, source_metadata::text,
		               created_at, updated_at, change_set::text, changes::text)::text)
		FROM v_deviations ORDER BY id`)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		out = append(out, s)
	}
	require.NoError(t, rows.Err())
	return out
}
