//go:build integration_test

package postgres_test

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	_ "github.com/jackc/pgx/v5/stdlib" // pgx to database/sql compatibility, for goose
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/netboxlabs/diode/diode-server/dbstore/postgres"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/migrator"
	"github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

const (
	countsQuery = `SELECT state, object_type, n FROM ingestion_log_state_object_type_counts
		WHERE n <> 0 ORDER BY 1, 2`
	recountQuery = `SELECT state, COALESCE(object_type, ''), COUNT(*) FROM ingestion_logs
		WHERE state IS NOT NULL GROUP BY 1, 2 ORDER BY 1, 2`
	logRowsQuery     = `SELECT COUNT(*) FROM ingestion_log_state_object_type_counts_log`
	lockWaitersQuery = `SELECT COUNT(*) FROM pg_stat_activity
		WHERE wait_event_type = 'Lock' AND datname = current_database()`
	foldSQL    = `SELECT fold_ingestion_log_state_object_type_counts_log(1000)`
	rebuildSQL = `SELECT rebuild_ingestion_log_state_object_type_counts()`
	waitLimit  = 10 * time.Second
)

// startMigratedPostgres starts a Postgres container, applies the diode
// migrations and returns a pool connected to it.
func startMigratedPostgres(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()

	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:16-alpine",
			ExposedPorts: []string{"5432/tcp"},
			Env:          map[string]string{"POSTGRES_USER": "diode", "POSTGRES_PASSWORD": "diode", "POSTGRES_DB": "diode"},
			WaitingFor:   wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(60 * time.Second),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = testcontainers.TerminateContainer(ctr) })

	host, err := ctr.Host(ctx)
	require.NoError(t, err)
	port, err := ctr.MappedPort(ctx, "5432/tcp")
	require.NoError(t, err)
	dsn := fmt.Sprintf("postgres://diode:diode@%s:%s/diode?sslmode=disable", host, port.Port())

	db, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	m, err := migrator.NewMigrator(slog.Default(), "postgres", db, "migrations", "")
	require.NoError(t, err)
	require.NoError(t, m.Run(ctx, migrator.OperationUp))

	pool, err := pgxpool.New(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

type querier interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

type countCell struct {
	State      int32
	ObjectType string
	N          int64
}

// countsLogSuite is the set of steps the counter log tests share. The
// product steps write through the repository methods the reconciler calls;
// the SQL steps reach below them for the cases that test the database
// objects themselves.
type countsLogSuite struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
	repo *postgres.Repository
}

// newCountsLogSuite starts a test with no ingestion logs, counters or log
// entries.
func newCountsLogSuite(t *testing.T, pool *pgxpool.Pool) *countsLogSuite {
	t.Helper()
	s := &countsLogSuite{t: t, ctx: context.Background(), pool: pool, repo: postgres.NewRepository(pool)}
	s.exec(`TRUNCATE ingestion_logs, ingestion_log_state_object_type_counts,
		ingestion_log_state_object_type_counts_log RESTART IDENTITY CASCADE`)
	return s
}

func newIngestionLog(externalID, objectType string, state reconcilerpb.State) *reconcilerpb.IngestionLog {
	return &reconcilerpb.IngestionLog{Id: externalID, State: state, ObjectType: objectType, IngestionTs: 1}
}

// createLog creates an ingestion log the way the ingest path does.
func (s *countsLogSuite) createLog(externalID, objectType string, state reconcilerpb.State) int32 {
	s.t.Helper()
	id, err := s.repo.CreateIngestionLog(s.ctx, newIngestionLog(externalID, objectType, state), nil, externalID)
	require.NoError(s.t, err)
	return *id
}

// setStates moves ingestion logs to a state the way the processors do.
func (s *countsLogSuite) setStates(state reconcilerpb.State, ids ...int32) {
	s.t.Helper()
	for _, id := range ids {
		require.NoError(s.t, s.repo.UpdateIngestionLogStateWithError(s.ctx, id, state, nil))
	}
}

// openIngest creates an ingestion log in an ingest transaction and keeps it
// open; the returned func commits it. A test that ends first commits it on
// cleanup, so its locks never outlive the test.
func (s *countsLogSuite) openIngest(externalID, objectType string) (commit func()) {
	s.t.Helper()
	created, release, done := make(chan error, 1), make(chan struct{}), make(chan error, 1)
	var once sync.Once
	var result error
	end := func() error {
		once.Do(func() { close(release); result = <-done })
		return result
	}
	go func() {
		done <- s.repo.WithDedupLocks(s.ctx, []string{externalID}, func(tx ops.DedupRepository) error {
			_, err := tx.CreateIngestionLog(s.ctx, newIngestionLog(externalID, objectType, reconcilerpb.State_QUEUED), nil, externalID)
			created <- err
			<-release
			return err
		})
	}()
	s.t.Cleanup(func() { _ = end() })
	require.NoError(s.t, <-created)
	return func() { require.NoError(s.t, end()) }
}

// fold folds the counter log, up to the test's whole log, and returns how
// many entries it moved.
func (s *countsLogSuite) fold() int64 {
	s.t.Helper()
	return s.foldAtMost(1000)
}

// foldAtMost folds at most maxEntries log entries and returns how many it moved.
func (s *countsLogSuite) foldAtMost(maxEntries int32) int64 {
	s.t.Helper()
	folded, err := s.repo.FoldIngestionLogStateObjectTypeCountsLog(s.ctx, maxEntries)
	require.NoError(s.t, err)
	return folded
}

// requireFoldSkips checks that a fold returns at once without folding.
func (s *countsLogSuite) requireFoldSkips() {
	s.t.Helper()
	s.requireNoWait(func() error {
		folded, err := s.repo.FoldIngestionLogStateObjectTypeCountsLog(s.ctx, 1000)
		if err == nil && folded != 0 {
			s.t.Errorf("folded %d entries while the log was held", folded)
		}
		return err
	})
}

// requireNoWait fails the test when f does not return in 5 s: the caller
// expects f not to wait for any lock.
func (s *countsLogSuite) requireNoWait(f func() error) {
	s.t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		require.NoError(s.t, err)
	case <-time.After(5 * time.Second):
		s.t.Fatal("did not finish within 5s: it waits for a lock")
	}
}

// start runs f in a goroutine and returns once f finished or waits for a
// lock; the returned func waits for f's result.
func (s *countsLogSuite) start(f func() error) (result func() error) {
	s.t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	var err error
	finished := false
	require.Eventually(s.t, func() bool {
		select {
		case err = <-done:
			finished = true
			return true
		default:
			return s.count(lockWaitersQuery) > 0
		}
	}, waitLimit, 10*time.Millisecond)
	return func() error {
		if finished {
			return err
		}
		select {
		case err := <-done:
			return err
		case <-time.After(waitLimit):
			s.t.Fatal("did not finish")
			return nil
		}
	}
}

// open begins a transaction that the test ends; cleanup rolls it back.
func (s *countsLogSuite) open() pgx.Tx {
	s.t.Helper()
	tx, err := s.pool.Begin(s.ctx)
	require.NoError(s.t, err)
	s.t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	return tx
}

// holdOpen runs sql in a transaction it keeps open; the returned func
// commits it.
func (s *countsLogSuite) holdOpen(sql string) (commit func()) {
	s.t.Helper()
	tx := s.open()
	_, err := tx.Exec(s.ctx, sql)
	require.NoError(s.t, err)
	return func() { require.NoError(s.t, tx.Commit(s.ctx)) }
}

// insertRow inserts an ingestion log row with SQL, through q.
func (s *countsLogSuite) insertRow(q querier, externalID, objectType string, state int) int32 {
	s.t.Helper()
	var id int32
	require.NoError(s.t, q.QueryRow(s.ctx, `
INSERT INTO ingestion_logs (external_id, object_type, state, entity_hash, ingestion_ts)
VALUES ($1, $2, $3, $1, 1) RETURNING id`, externalID, objectType, state).Scan(&id))
	return id
}

// setStateRow sets the state of ingestion log rows with SQL, through q.
func (s *countsLogSuite) setStateRow(q querier, state int, ids ...int32) {
	s.t.Helper()
	_, err := q.Exec(s.ctx, `UPDATE ingestion_logs SET state = $1 WHERE id = ANY($2)`, state, ids)
	require.NoError(s.t, err)
}

// exec runs sql on the pool.
func (s *countsLogSuite) exec(sql string) {
	s.t.Helper()
	_, err := s.pool.Exec(s.ctx, sql)
	require.NoError(s.t, err)
}

// count runs a query that returns one number.
func (s *countsLogSuite) count(query string) int {
	s.t.Helper()
	var n int
	require.NoError(s.t, s.pool.QueryRow(s.ctx, query).Scan(&n))
	return n
}

// cells runs a query that returns (state, object_type, count) rows.
func (s *countsLogSuite) cells(query string) []countCell {
	s.t.Helper()
	rows, err := s.pool.Query(s.ctx, query)
	require.NoError(s.t, err)
	cells, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (countCell, error) {
		var c countCell
		return c, row.Scan(&c.State, &c.ObjectType, &c.N)
	})
	require.NoError(s.t, err)
	return cells
}

// requireCountersMatchRecount checks every counter cell against a count of
// the ingestion logs.
func (s *countsLogSuite) requireCountersMatchRecount() {
	s.t.Helper()
	require.Equal(s.t, s.cells(recountQuery), s.cells(countsQuery))
}

func TestStateCountsLog(t *testing.T) {
	pool := startMigratedPostgres(t)

	t.Run("the counters change only when the log is folded", func(t *testing.T) {
		s := newCountsLogSuite(t, pool)
		a := s.createLog("a", "dcim.site", reconcilerpb.State_QUEUED)
		s.createLog("b", "dcim.site", reconcilerpb.State_QUEUED)
		c := s.createLog("c", "ipam.ipaddress", reconcilerpb.State_QUEUED)
		s.setStates(reconcilerpb.State_APPLIED, a, c)
		s.exec(fmt.Sprintf(`DELETE FROM ingestion_logs WHERE id = %d`, a))

		require.Empty(t, s.cells(countsQuery))

		require.Positive(t, s.fold())
		s.requireCountersMatchRecount()
		require.Zero(t, s.count(logRowsQuery))
		require.Zero(t, s.fold())
	})

	t.Run("a fold moves at most the given number of the oldest log entries", func(t *testing.T) {
		s := newCountsLogSuite(t, pool)
		for _, externalID := range []string{"a", "b", "c"} {
			s.createLog(externalID, "dcim.site", reconcilerpb.State_QUEUED)
		}
		newest := s.count(`SELECT MAX(id) FROM ingestion_log_state_object_type_counts_log`)

		require.EqualValues(t, 2, s.foldAtMost(2))
		require.Equal(t, newest, s.count(`SELECT MIN(id) FROM ingestion_log_state_object_type_counts_log`))
		require.Equal(t, 1, s.count(logRowsQuery))
		require.Equal(t, []countCell{{State: int32(reconcilerpb.State_QUEUED), ObjectType: "dcim.site", N: 2}}, s.cells(countsQuery))

		require.EqualValues(t, 1, s.foldAtMost(2))
		s.requireCountersMatchRecount()
	})

	// The reconciler folds on connections that live for a long time, so the
	// fold's plan is cached while the log is idle, and a burst then runs on it.
	t.Run("a fold of a burst after an idle period stays fast", func(t *testing.T) {
		s := newCountsLogSuite(t, pool)
		cfg, err := pgxpool.ParseConfig(pool.Config().ConnString())
		require.NoError(t, err)
		cfg.MaxConns = 1
		tickerPool, err := pgxpool.NewWithConfig(s.ctx, cfg)
		require.NoError(t, err)
		defer tickerPool.Close()
		s.repo = postgres.NewRepository(tickerPool)

		// Idle: the table statistics say one entry, and the ticker ticks on.
		s.insertRow(s.pool, "idle", "dcim.site", 1)
		s.exec(`VACUUM ANALYZE ingestion_log_state_object_type_counts_log`)
		for range 10 {
			s.foldAtMost(100_000)
		}

		s.exec(`INSERT INTO ingestion_log_state_object_type_counts_log (state, object_type, delta)
			SELECT 1, 'dcim.site', 1 FROM generate_series(1, 10000)`)
		start := time.Now()
		require.EqualValues(t, 10_000, s.foldAtMost(100_000))
		require.Less(t, time.Since(start), time.Second)
	})

	// The ingest transaction creates a fresh ingestion log, then marks the
	// prior one a duplicate. The auto-apply claim takes that prior log first
	// and moves it to APPLYING. Neither may take a row the other can hold, or
	// the two lock in opposite orders.
	t.Run("an ingest and an auto-apply claim on the same object type do not deadlock", func(t *testing.T) {
		s := newCountsLogSuite(t, pool)
		prior := s.createLog("prior", "dcim.site", reconcilerpb.State_QUEUED)

		var claimed []ops.QueuedIngestionLog
		var claimResult func() error
		err := s.repo.WithDedupLocks(s.ctx, []string{"fresh"}, func(tx ops.DedupRepository) error {
			if _, err := tx.CreateIngestionLog(s.ctx, newIngestionLog("fresh", "dcim.site", reconcilerpb.State_QUEUED), nil, "fresh"); err != nil {
				return err
			}
			claimResult = s.start(func() error {
				var err error
				claimed, err = s.repo.ClaimQueuedForAutoApply(s.ctx, 50)
				return err
			})
			_, err := tx.BulkMarkDuplicates(s.ctx, map[int32]int32{prior: 1})
			return err
		})
		require.NoError(t, err)
		require.NoError(t, claimResult())
		require.Len(t, claimed, 1)
		require.Equal(t, prior, claimed[0].ID)
	})

	t.Run("a fold neither waits for nor blocks a writer", func(t *testing.T) {
		s := newCountsLogSuite(t, pool)
		s.createLog("committed", "dcim.site", reconcilerpb.State_QUEUED)
		commitIngest := s.openIngest("open", "dcim.site")

		s.requireNoWait(func() error { _, err := s.repo.FoldIngestionLogStateObjectTypeCountsLog(s.ctx, 1000); return err })
		require.Equal(t, []countCell{{State: 1, ObjectType: "dcim.site", N: 1}}, s.cells(countsQuery))

		// A fold that has not committed yet holds its log rows and counter
		// cells; a writer still records its change.
		commitIngest()
		commitFold := s.holdOpen(foldSQL)
		s.requireNoWait(func() error {
			id := s.createLog("during-fold", "dcim.site", reconcilerpb.State_QUEUED)
			return s.repo.UpdateIngestionLogStateWithError(s.ctx, id, reconcilerpb.State_APPLIED, nil)
		})
		commitFold()

		s.fold()
		s.requireCountersMatchRecount()
	})

	t.Run("a fold skips while another fold runs", func(t *testing.T) {
		s := newCountsLogSuite(t, pool)
		s.insertRow(s.pool, "a", "dcim.site", 1)
		commitOther := s.holdOpen(foldSQL)
		s.insertRow(s.pool, "b", "dcim.site", 1)

		s.requireFoldSkips()
		commitOther()

		require.Equal(t, int64(1), s.fold())
		s.requireCountersMatchRecount()
	})

	t.Run("a fold skips while a rebuild runs", func(t *testing.T) {
		s := newCountsLogSuite(t, pool)
		s.insertRow(s.pool, "a", "dcim.site", 1)
		commitRebuild := s.holdOpen(rebuildSQL)
		s.insertRow(s.pool, "b", "dcim.site", 1)

		s.requireFoldSkips()
		commitRebuild()

		s.fold()
		s.requireCountersMatchRecount()
	})

	t.Run("a rebuild absorbs the unfolded log", func(t *testing.T) {
		s := newCountsLogSuite(t, pool)
		s.insertRow(s.pool, "a", "dcim.site", 1)
		s.insertRow(s.pool, "b", "dcim.device", 3)
		s.exec(`INSERT INTO ingestion_log_state_object_type_counts (state, object_type, n) VALUES (7, 'stale', 5)`)

		s.exec(rebuildSQL)
		require.Zero(t, s.count(logRowsQuery))
		s.fold()
		s.requireCountersMatchRecount()
	})

	// The rebuild counts the committed rows and drops the log entries of the
	// same snapshot: a writer that commits after it is neither counted nor
	// dropped, so the next fold adds it exactly once.
	t.Run("a rebuild during an open writer counts its change exactly once", func(t *testing.T) {
		s := newCountsLogSuite(t, pool)
		s.insertRow(s.pool, "committed", "dcim.site", 1)
		writer := s.open()
		s.setStateRow(writer, 3, s.insertRow(writer, "open", "dcim.site", 1))

		s.requireNoWait(func() error { _, err := s.pool.Exec(s.ctx, rebuildSQL); return err })
		require.NoError(t, writer.Commit(s.ctx))

		s.fold()
		s.requireCountersMatchRecount()
	})

	// A transaction whose trigger fired before the migration committed bumped
	// its counter cell itself. A rebuild must count that writer once it
	// commits, not overwrite its bump with a count taken before.
	t.Run("a rebuild during a writer that bumped a counter cell before the migration keeps its bump", func(t *testing.T) {
		s := newCountsLogSuite(t, pool)
		s.insertRow(s.pool, "committed", "dcim.site", 1)
		s.exec(rebuildSQL)

		writer := s.open()
		s.insertRow(writer, "open", "dcim.site", 1)
		_, err := writer.Exec(s.ctx, `DELETE FROM ingestion_log_state_object_type_counts_log`)
		require.NoError(t, err)
		_, err = writer.Exec(s.ctx, `INSERT INTO ingestion_log_state_object_type_counts (state, object_type, n)
			VALUES (1, 'dcim.site', 1)
			ON CONFLICT (state, object_type) DO UPDATE SET n = ingestion_log_state_object_type_counts.n + 1`)
		require.NoError(t, err)

		rebuilt := s.start(func() error { _, err := s.pool.Exec(s.ctx, rebuildSQL); return err })
		require.NoError(t, writer.Commit(s.ctx))
		require.NoError(t, rebuilt())

		s.requireCountersMatchRecount()
	})

	t.Run("a fold in a database without the counter log reports it", func(t *testing.T) {
		s := newCountsLogSuite(t, pool)
		s.exec(`ALTER FUNCTION fold_ingestion_log_state_object_type_counts_log(INT) RENAME TO fold_hidden`)
		t.Cleanup(func() {
			s.exec(`ALTER FUNCTION fold_hidden(INT) RENAME TO fold_ingestion_log_state_object_type_counts_log`)
		})

		folded, err := s.repo.FoldIngestionLogStateObjectTypeCountsLog(s.ctx, 1000)
		require.ErrorIs(t, err, ops.ErrNoCounterLog)
		require.Zero(t, folded)
	})

	// The error names the fold function, but the function exists: a role
	// that may not run it is a failure to report, not a database to skip.
	t.Run("a fold the database role may not run reports that error", func(t *testing.T) {
		s := newCountsLogSuite(t, pool)
		s.exec(`CREATE ROLE no_fold LOGIN PASSWORD 'no_fold'`)
		s.exec(`REVOKE EXECUTE ON FUNCTION fold_ingestion_log_state_object_type_counts_log(INT) FROM PUBLIC`)
		t.Cleanup(func() {
			s.exec(`GRANT EXECUTE ON FUNCTION fold_ingestion_log_state_object_type_counts_log(INT) TO PUBLIC`)
			s.exec(`DROP ROLE no_fold`)
		})
		cfg, err := pgxpool.ParseConfig(pool.Config().ConnString())
		require.NoError(t, err)
		cfg.ConnConfig.User, cfg.ConnConfig.Password = "no_fold", "no_fold"
		noFoldPool, err := pgxpool.NewWithConfig(s.ctx, cfg)
		require.NoError(t, err)
		defer noFoldPool.Close()

		_, err = postgres.NewRepository(noFoldPool).FoldIngestionLogStateObjectTypeCountsLog(s.ctx, 1000)
		require.NotErrorIs(t, err, ops.ErrNoCounterLog)
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "42501", pgErr.Code)
	})

	// Only a missing fold function means "not migrated yet": a fold that
	// fails on another missing function is a failure to report.
	t.Run("a fold that fails on another missing function reports that error", func(t *testing.T) {
		s := newCountsLogSuite(t, pool)
		s.exec(`ALTER FUNCTION fold_ingestion_log_state_object_type_counts_log(INT) RENAME TO fold_kept`)
		s.exec(`CREATE FUNCTION fold_ingestion_log_state_object_type_counts_log(max_entries INT)
			RETURNS BIGINT AS $$ BEGIN RETURN missing_helper(); END; $$ LANGUAGE plpgsql`)
		t.Cleanup(func() {
			s.exec(`DROP FUNCTION fold_ingestion_log_state_object_type_counts_log(INT)`)
			s.exec(`ALTER FUNCTION fold_kept(INT) RENAME TO fold_ingestion_log_state_object_type_counts_log`)
		})

		_, err := s.repo.FoldIngestionLogStateObjectTypeCountsLog(s.ctx, 1000)
		require.Error(t, err)
		require.NotErrorIs(t, err, ops.ErrNoCounterLog)
		require.ErrorContains(t, err, "missing_helper")
	})

	// A writer whose trigger started with the log body before the migration's
	// Down commits inserts into the log after it, so the Down leaves the log
	// table in place for it. A writer that commits after the Down's recount
	// is missing from the counters until the next Up recounts them.
	t.Run("a writer during the migration's Down does not fail, and the next Up counts it", func(t *testing.T) {
		s := newCountsLogSuite(t, pool)
		s.insertRow(s.pool, "before", "dcim.site", 1)
		s.fold()
		db, err := sql.Open("pgx", pool.Config().ConnString())
		require.NoError(t, err)
		require.NoError(t, goose.SetDialect("postgres"))
		t.Cleanup(func() {
			require.NoError(t, goose.Up(db, "migrations"))
			_ = db.Close()
		})

		straddler := s.openIngest("straddler", "dcim.site")
		// The Down's rebuild waits for this lock, so the Down stops after it
		// replaced the trigger functions and before it commits.
		holdRebuild := s.open()
		_, err = holdRebuild.Exec(s.ctx, `LOCK TABLE ingestion_log_state_object_type_counts IN ROW EXCLUSIVE MODE`)
		require.NoError(t, err)
		down := s.start(func() error { return goose.DownTo(db, "migrations", 20261204000001) })

		s.requireNoWait(func() error {
			_, err := s.pool.Exec(s.ctx, `INSERT INTO ingestion_logs (external_id, object_type, state, entity_hash, ingestion_ts)
				VALUES ('during', 'dcim.site', 1, 'during', 1)`)
			return err
		})
		require.NoError(t, holdRebuild.Commit(s.ctx))
		require.NoError(t, down())
		straddler()
		require.NotEqual(t, s.cells(recountQuery), s.cells(countsQuery), "the Down's recount counted the straddling writer")

		require.NoError(t, goose.Up(db, "migrations"))
		require.Zero(t, s.count(logRowsQuery))
		s.requireCountersMatchRecount()
	})

	// The recount that ends each direction scans every ingestion log, and here
	// waits for a lock, longer than the session lets a statement run.
	t.Run("the migration's recount outlasts the session's statement timeout", func(t *testing.T) {
		s := newCountsLogSuite(t, pool)
		db, err := sql.Open("pgx", pool.Config().ConnString()+"&statement_timeout=500")
		require.NoError(t, err)
		require.NoError(t, goose.SetDialect("postgres"))
		t.Cleanup(func() {
			require.NoError(t, goose.Up(db, "migrations"))
			_ = db.Close()
		})

		for _, migrate := range []func() error{
			func() error { return goose.DownTo(db, "migrations", 20261204000001) },
			func() error { return goose.Up(db, "migrations") },
		} {
			release := s.holdOpen(`LOCK TABLE ingestion_log_state_object_type_counts IN ROW EXCLUSIVE MODE`)
			result := s.start(migrate)
			time.Sleep(time.Second)
			release()
			require.NoError(t, result())
		}
	})
}
