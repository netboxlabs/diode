//go:build integration_test

package postgres_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/netboxlabs/diode/diode-server/dbstore/postgres"
	"github.com/netboxlabs/diode/diode-server/entityhash"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/netboxdiodeplugin"
	pluginmocks "github.com/netboxlabs/diode/diode-server/netboxdiodeplugin/mocks"
	"github.com/netboxlabs/diode/diode-server/reconciler"
	"github.com/netboxlabs/diode/diode-server/reconciler/changeset"
	"github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

// seedLog inserts an ingestion log in state, with one change set on branch
// when withChangeSet is set (nil branch is main). It returns the log's ID.
func seedLog(t *testing.T, repo *postgres.Repository, state reconcilerpb.State, withChangeSet bool, branch *string) int32 {
	t.Helper()
	ctx := context.Background()
	entity := &diodepb.Entity{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: uuid.NewString()}}}
	id, err := repo.CreateIngestionLog(ctx, &reconcilerpb.IngestionLog{
		Id: uuid.NewString(), ObjectType: "dcim.site", State: reconcilerpb.State_QUEUED, Entity: entity,
	}, nil, uuid.NewString())
	require.NoError(t, err)
	if withChangeSet {
		_, err = repo.CreateChangeSet(ctx, changeset.ChangeSet{ID: uuid.NewString(), BranchID: branch}, *id)
		require.NoError(t, err)
	}
	require.NoError(t, repo.UpdateIngestionLogStateWithError(ctx, *id, state, nil))
	return *id
}

type statsRow struct {
	state             int32
	duplicateCount    int32
	requeuedFromState *int32
}

func readStats(t *testing.T, pool *pgxpool.Pool, id int32) statsRow {
	t.Helper()
	var row statsRow
	require.NoError(t, pool.QueryRow(context.Background(),
		`SELECT state, duplicate_count, requeued_from_state FROM ingestion_logs_stats WHERE ingestion_log_id = $1`, id).
		Scan(&row.state, &row.duplicateCount, &row.requeuedFromState))
	return row
}

// BulkMarkDuplicates always bumps the duplicate count. Which priors it
// requeues depends on the policy: without SkipApplied it requeues APPLIED,
// FAILED and NO_CHANGES (today's drift re-check). With SkipApplied it leaves
// APPLIED and NO_CHANGES priors alone when their latest change set is on the
// given branch (no change set counts as main), and still requeues FAILED.
func TestBulkMarkDuplicatesSkipAppliedPolicy(t *testing.T) {
	ctx := context.Background()
	pool := startMigratedPostgres(t)
	repo := postgres.NewRepository(pool)
	br := "br123456"

	type prior struct {
		name          string
		state         reconcilerpb.State
		withChangeSet bool
		branch        *string
	}
	priors := []prior{
		{"applied on main", reconcilerpb.State_APPLIED, true, nil},
		{"applied on br", reconcilerpb.State_APPLIED, true, &br},
		{"no changes", reconcilerpb.State_NO_CHANGES, false, nil},
		{"failed", reconcilerpb.State_FAILED, true, nil},
		{"open", reconcilerpb.State_OPEN, true, nil},
		{"ignored", reconcilerpb.State_IGNORED, true, nil},
	}

	tests := []struct {
		name         string
		policy       ops.DuplicatePolicy
		wantRequeued map[string]bool
	}{
		{
			name:   "option off requeues every applied, failed and no-changes prior",
			policy: ops.DuplicatePolicy{},
			wantRequeued: map[string]bool{
				"applied on main": true, "applied on br": true, "no changes": true, "failed": true,
			},
		},
		{
			name:   "option on, main is default: only failed and the prior applied on another branch are requeued",
			policy: ops.DuplicatePolicy{SkipApplied: true},
			wantRequeued: map[string]bool{
				"applied on br": true, "failed": true,
			},
		},
		{
			name:   "option on, br is default: a prior applied on main or without change set is re-planned on br",
			policy: ops.DuplicatePolicy{SkipApplied: true, BranchID: br},
			wantRequeued: map[string]bool{
				"applied on main": true, "no changes": true, "failed": true,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ids := make(map[string]int32, len(priors))
			increments := make(map[int32]int32, len(priors))
			for _, p := range priors {
				id := seedLog(t, repo, p.state, p.withChangeSet, p.branch)
				ids[p.name] = id
				increments[id] = 2
			}

			requeued, err := repo.BulkMarkDuplicates(ctx, increments, tt.policy)
			require.NoError(t, err)

			for _, p := range priors {
				id := ids[p.name]
				row := readStats(t, pool, id)
				require.Equal(t, int32(2), row.duplicateCount, p.name)
				if tt.wantRequeued[p.name] {
					require.True(t, requeued[id], "%s: requeued", p.name)
					require.Equal(t, int32(reconcilerpb.State_QUEUED), row.state, p.name)
					require.NotNil(t, row.requeuedFromState, p.name)
					require.Equal(t, int32(p.state), *row.requeuedFromState, p.name)
				} else {
					require.False(t, requeued[id], "%s: not requeued", p.name)
					require.Equal(t, int32(p.state), row.state, "%s: state kept", p.name)
					require.Nil(t, row.requeuedFromState, p.name)
				}
			}
		})
	}
}

// End to end through Ops on a real database: an entity Diode applied and
// then receives again unchanged is skipped. Nothing is queued, so no
// processor claims it and NetBox is not called; no ingestion log, change set
// or change is written, only the duplicate count moves. A changed entity is
// a new ingestion log, queued for plan. The same re-ingest with the option
// off requeues the applied prior, as today.
func TestOpsSkipPreviouslyAppliedEndToEnd(t *testing.T) {
	ctx := context.Background()
	pool := startMigratedPostgres(t)
	repo := postgres.NewRepository(pool)

	newOps := func(t *testing.T, opts ...reconciler.OpsOption) *reconciler.Ops {
		nb := pluginmocks.NewNetBoxAPI(t)
		// The refresher is the only NetBox call Ops may make here.
		nb.EXPECT().GetDefaultBranch(mock.Anything).Return((*netboxdiodeplugin.Branch)(nil), nil)
		o := reconciler.NewOps(repo, nb, slog.Default(), nil, opts...)
		runCtx, cancel := context.WithCancel(ctx)
		t.Cleanup(cancel)
		o.Start(runCtx)
		require.Eventually(t, o.HasBranchLoaded, 5*time.Second, 10*time.Millisecond)
		return o
	}

	ingest := func(t *testing.T, o *reconciler.Ops, name string) *ops.CreateIngestionLogResult {
		entity := &diodepb.Entity{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: name}}}
		hash, err := entityhash.NewEntityFingerprinter().GenerateEntityHash(entity)
		require.NoError(t, err)
		results, err := o.BulkCreateIngestionLogs(ctx, []*reconcilerpb.IngestionLog{{
			Id: uuid.NewString(), ObjectType: "dcim.site", State: reconcilerpb.State_QUEUED, Entity: entity,
		}}, [][]byte{nil}, []string{hash})
		require.NoError(t, err)
		require.Len(t, results, 1)
		return results[0]
	}

	count := func(t *testing.T, table string) int {
		var n int
		require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n))
		return n
	}

	skipping := newOps(t, reconciler.WithSkipPreviouslyApplied(true))

	// Day 1: first ingest, planned and applied on main.
	first := ingest(t, skipping, "site-1")
	require.False(t, first.WasDuplicate)
	claimed, err := repo.ClaimQueuedForAutoApply(ctx, 10)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	_, err = repo.BulkPersistChangeSets(ctx, []ops.BulkPersistItem{{
		IngestionLogID: first.ID,
		ChangeSet:      changeset.ChangeSet{ID: uuid.NewString()},
		NewState:       reconcilerpb.State_APPLIED,
	}}, 5)
	require.NoError(t, err)
	logs, changeSets := count(t, "ingestion_logs"), count(t, "change_sets")

	// Day 2: the same entity again.
	again := ingest(t, skipping, "site-1")
	require.True(t, again.WasDuplicate)
	require.True(t, again.Skipped)
	require.False(t, again.Requeued)
	require.Equal(t, first.ID, again.ID)
	require.Equal(t, int32(reconcilerpb.State_APPLIED), readStats(t, pool, first.ID).state)
	require.Equal(t, int32(1), readStats(t, pool, first.ID).duplicateCount)
	require.Equal(t, logs, count(t, "ingestion_logs"), "no new ingestion log")
	require.Equal(t, changeSets, count(t, "change_sets"), "no new change set")
	claimed, err = repo.ClaimQueuedForAutoApply(ctx, 10)
	require.NoError(t, err)
	require.Empty(t, claimed, "nothing queued for plan/apply")

	// A changed entity is new data: a new ingestion log, queued.
	changed := ingest(t, skipping, "site-1-renamed")
	require.False(t, changed.WasDuplicate)
	require.False(t, changed.Skipped)
	claimed, err = repo.ClaimQueuedForAutoApply(ctx, 10)
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.Equal(t, changed.ID, claimed[0].ID)

	// Option off: the same re-ingest requeues the applied prior for re-plan.
	requeuing := newOps(t)
	third := ingest(t, requeuing, "site-1")
	require.True(t, third.Requeued)
	require.False(t, third.Skipped)
	require.Equal(t, int32(reconcilerpb.State_QUEUED), readStats(t, pool, first.ID).state)
}
