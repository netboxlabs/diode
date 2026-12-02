package reconciler_test

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	diodeErrors "github.com/netboxlabs/diode/diode-server/errors"
	pb "github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/netboxdiodeplugin"
	pluginmocks "github.com/netboxlabs/diode/diode-server/netboxdiodeplugin/mocks"
	"github.com/netboxlabs/diode/diode-server/reconciler"
	"github.com/netboxlabs/diode/diode-server/reconciler/changeset"
	"github.com/netboxlabs/diode/diode-server/reconciler/mocks"
	"github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

// Every plan on a default branch that is missing or not ready fails, and
// planning on main instead would bypass the branch. The processors hold off,
// as they do while the branch is not yet known, and resume on their own once
// the branch is usable again.

func TestProcessors_UnusableDefaultBranchClaimsNothing(t *testing.T) {
	for _, status := range []string{netboxdiodeplugin.BranchStatusMissing, "merged", "pending-migrations"} {
		t.Run("ingest/"+status, func(t *testing.T) {
			repo := mocks.NewRepository(t)
			mockOps := mocks.NewIngestionProcessorOps(t)
			mockOps.On("HasBranchLoaded").Return(true)
			mockOps.On("DefaultBranch", mock.Anything).Return(&netboxdiodeplugin.Branch{ID: "abc123", Status: status}, nil)

			p := reconciler.NewIngestionLogProcessor(newIngestionLogProcessorTestLogger(), reconciler.Config{}, repo, mockOps, mocks.NewMetrics(t), nil)
			runBriefly(t, p.Start)

			repo.AssertNotCalled(t, "ClaimQueuedIngestionLogs")
		})
		t.Run("auto-apply/"+status, func(t *testing.T) {
			repo := mocks.NewRepository(t)
			mockOps := mocks.NewIngestionProcessorOps(t)
			mockOps.On("HasBranchLoaded").Return(true)
			mockOps.On("DefaultBranch", mock.Anything).Return(&netboxdiodeplugin.Branch{ID: "abc123", Status: status}, nil)

			p := reconciler.NewAutoApplyProcessor(newIngestionLogProcessorTestLogger(), reconciler.Config{}, repo, mockOps, mocks.NewMetrics(t), nil)
			runBriefly(t, p.Start)

			repo.AssertNotCalled(t, "ClaimQueuedForAutoApply")
		})
	}
}

func TestIngestionLogProcessor_UsableDefaultBranchClaims(t *testing.T) {
	tests := []struct {
		name   string
		branch *netboxdiodeplugin.Branch
	}{
		{name: "no default branch", branch: nil},
		{name: "ready", branch: &netboxdiodeplugin.Branch{ID: "abc123", Status: netboxdiodeplugin.BranchStatusReady}},
		{name: "plugin without status", branch: &netboxdiodeplugin.Branch{ID: "abc123"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := mocks.NewRepository(t)
			mockOps := mocks.NewIngestionProcessorOps(t)
			mockOps.On("HasBranchLoaded").Return(true)
			mockOps.On("DefaultBranch", mock.Anything).Return(tt.branch, nil)
			repo.On("ClaimQueuedIngestionLogs", mock.Anything, mock.Anything).Return([]ops.QueuedIngestionLog{}, nil)

			p := reconciler.NewIngestionLogProcessor(newIngestionLogProcessorTestLogger(), reconciler.Config{}, repo, mockOps, mocks.NewMetrics(t), nil)
			runBriefly(t, p.Start)

			repo.AssertCalled(t, "ClaimQueuedIngestionLogs", mock.Anything, mock.Anything)
		})
	}
}

// The gate must reopen once the branch is usable, and warn once per period
// rather than once per poll.
func TestIngestionLogProcessor_ResumesWhenDefaultBranchBecomesUsable(t *testing.T) {
	repo := mocks.NewRepository(t)
	mockOps := mocks.NewIngestionProcessorOps(t)
	mockOps.On("HasBranchLoaded").Return(true)
	mockOps.On("DefaultBranch", mock.Anything).Return(&netboxdiodeplugin.Branch{ID: "abc123", Name: "dev", Status: "merged"}, nil).Times(3)
	mockOps.On("DefaultBranch", mock.Anything).Return(&netboxdiodeplugin.Branch{ID: "def456", Status: netboxdiodeplugin.BranchStatusReady}, nil)
	repo.On("ClaimQueuedIngestionLogs", mock.Anything, mock.Anything).Return([]ops.QueuedIngestionLog{}, nil)

	out := &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p := reconciler.NewIngestionLogProcessor(logger, reconciler.Config{}, repo, mockOps, mocks.NewMetrics(t), nil)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- p.Start(ctx) }()
	time.Sleep(defaultIdleIntervalsForWarnTest + time.Second)
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("processor did not exit")
	}

	repo.AssertCalled(t, "ClaimQueuedIngestionLogs", mock.Anything, mock.Anything)
	require.Equal(t, 1, strings.Count(out.String(), "default branch is not usable"))
	require.Equal(t, 1, strings.Count(out.String(), "default branch usable; resuming"))
}

// A branch can become unusable between two refreshes. When NetBox rejects it,
// the processor asks for a refresh so the gate closes without waiting for the
// next refresh interval.
func TestIngestionLogProcessor_BranchRejectionRefreshesDefaultBranch(t *testing.T) {
	repo := mocks.NewRepository(t)
	mockOps := mocks.NewIngestionProcessorOps(t)
	mockMetrics := mocks.NewMetrics(t)

	item := ops.QueuedIngestionLog{ID: 1, IngestionLog: &pb.IngestionLog{Id: "log-1"}}
	rejected := changeset.NewError("bulk plan failed", diodeErrors.ErrCodeBranchUnavailable, []byte("Selected branch is not ready."))

	mockOps.On("HasBranchLoaded").Return(true)
	mockOps.On("DefaultBranch", mock.Anything).Return(&netboxdiodeplugin.Branch{ID: "abc123", Status: netboxdiodeplugin.BranchStatusReady}, nil)
	repo.On("ClaimQueuedIngestionLogs", mock.Anything, mock.Anything).Return([]ops.QueuedIngestionLog{item}, nil).Once()
	repo.On("ClaimQueuedIngestionLogs", mock.Anything, mock.Anything).Return([]ops.QueuedIngestionLog{}, nil)
	mockOps.On("BulkPlan", mock.Anything, mock.Anything, "abc123").Return([]ops.BulkGenerateChangeSetResult{{IngestionLogID: 1, Err: rejected}})
	mockOps.On("RefreshDefaultBranch", mock.Anything).Return((*netboxdiodeplugin.Branch)(nil), nil)
	mockMetrics.On("RecordChangeSetCreate", mock.Anything, false, int64(0))

	p := reconciler.NewIngestionLogProcessor(newIngestionLogProcessorTestLogger(), reconciler.Config{}, repo, mockOps, mockMetrics, nil)
	runBriefly(t, p.Start)

	mockOps.AssertCalled(t, "RefreshDefaultBranch", mock.Anything)
}

// fakeBranchMetrics records each SetDefaultBranchReady call.
type fakeBranchMetrics struct {
	mu    sync.Mutex
	ready []bool
}

func (f *fakeBranchMetrics) SetDefaultBranchReady(_ context.Context, ready bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ready = append(f.ready, ready)
}

func (f *fakeBranchMetrics) calls() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]bool(nil), f.ready...)
}

func TestOpsBranchRefresherRecordsReadiness(t *testing.T) {
	tests := []struct {
		name      string
		branch    *netboxdiodeplugin.Branch
		fetchErr  error
		wantReady bool
	}{
		{name: "no default branch", branch: nil, wantReady: true},
		{name: "plugin without endpoint", branch: nil, fetchErr: netboxdiodeplugin.ErrDefaultBranchNotFound, wantReady: true},
		{name: "plugin without status", branch: &netboxdiodeplugin.Branch{ID: "abc123", Name: "dev"}, wantReady: true},
		{name: "ready", branch: &netboxdiodeplugin.Branch{ID: "abc123", Name: "dev", Status: "ready"}, wantReady: true},
		{name: "merged", branch: &netboxdiodeplugin.Branch{ID: "abc123", Name: "dev", Status: "merged"}, wantReady: false},
		{name: "missing", branch: &netboxdiodeplugin.Branch{Status: netboxdiodeplugin.BranchStatusMissing}, wantReady: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := &lockedBuffer{}
			logger := slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{Level: slog.LevelDebug}))
			mockNetBoxClient := pluginmocks.NewNetBoxAPI(t)
			mockNetBoxClient.EXPECT().GetDefaultBranch(mock.Anything).Return(tt.branch, tt.fetchErr)
			metrics := &fakeBranchMetrics{}

			opsInstance := reconciler.NewOps(mocks.NewRepository(t), mockNetBoxClient, logger, nil, reconciler.WithBranchMetrics(metrics))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			opsInstance.Start(ctx)

			require.Eventually(t, func() bool { return len(metrics.calls()) > 0 }, 2*time.Second, 10*time.Millisecond)
			require.Equal(t, tt.wantReady, metrics.calls()[0])
			require.Equal(t, !tt.wantReady, strings.Contains(out.String(), "default branch is not usable"))
		})
	}
}

// The auto-apply policy re-plans server-side, so NetBox can reject the branch
// on that call too.
func TestIngestionLogProcessor_AutoApplyBranchRejectionRefreshesDefaultBranch(t *testing.T) {
	repo := mocks.NewRepository(t)
	mockOps := mocks.NewIngestionProcessorOps(t)
	mockMetrics := mocks.NewMetrics(t)

	item := ops.QueuedIngestionLog{ID: 1, IngestionLog: &pb.IngestionLog{Id: "log-1"}}
	cs := &changeset.ChangeSet{Changes: []changeset.Change{{ChangeType: changeset.ChangeTypeCreate, ObjectType: "dcim.site"}}}
	rejected := changeset.NewError("bulk plan-apply failed", diodeErrors.ErrCodeBranchUnavailable, []byte("Selected branch is not ready."))

	mockOps.On("HasBranchLoaded").Return(true)
	mockOps.On("DefaultBranch", mock.Anything).Return(&netboxdiodeplugin.Branch{ID: "abc123", Status: netboxdiodeplugin.BranchStatusReady}, nil)
	repo.On("ClaimQueuedIngestionLogs", mock.Anything, mock.Anything).Return([]ops.QueuedIngestionLog{item}, nil).Once()
	repo.On("ClaimQueuedIngestionLogs", mock.Anything, mock.Anything).Return([]ops.QueuedIngestionLog{}, nil)
	mockOps.On("BulkPlan", mock.Anything, mock.Anything, "abc123").Return([]ops.BulkGenerateChangeSetResult{{IngestionLogID: 1, ChangeSetID: int32Ptr(10), ChangeSet: cs}})
	mockOps.On("BulkPlanApply", mock.Anything, mock.Anything, "abc123").Return([]ops.BulkPlanApplyResult{{IngestionLogID: 1, PlanErr: rejected}})
	mockOps.On("RefreshDefaultBranch", mock.Anything).Return((*netboxdiodeplugin.Branch)(nil), nil)
	mockMetrics.On("RecordChangeSetCreate", mock.Anything, true, int64(1))
	mockMetrics.On("RecordChangeSetApply", mock.Anything, false, int64(0))

	policy := reconciler.AutoApplyPolicy(func(_ *pb.IngestionLog, _ *changeset.ChangeSet) bool { return true })
	p := reconciler.NewIngestionLogProcessor(newIngestionLogProcessorTestLogger(), reconciler.Config{}, repo, mockOps, mockMetrics, nil, reconciler.WithAutoApplyPolicy(policy))
	runBriefly(t, p.Start)

	mockOps.AssertCalled(t, "RefreshDefaultBranch", mock.Anything)
}

// Without a status from the plugin, a refresh cannot close the gate, so a
// rejection must not cost an extra request per batch.
func TestIngestionLogProcessor_BranchRejectionWithoutStatusDoesNotRefresh(t *testing.T) {
	repo := mocks.NewRepository(t)
	mockOps := mocks.NewIngestionProcessorOps(t)
	mockMetrics := mocks.NewMetrics(t)

	item := ops.QueuedIngestionLog{ID: 1, IngestionLog: &pb.IngestionLog{Id: "log-1"}}
	rejected := changeset.NewError("bulk plan failed", diodeErrors.ErrCodeBranchUnavailable, []byte("Selected branch is not ready."))

	mockOps.On("HasBranchLoaded").Return(true)
	mockOps.On("DefaultBranch", mock.Anything).Return(&netboxdiodeplugin.Branch{ID: "abc123"}, nil)
	repo.On("ClaimQueuedIngestionLogs", mock.Anything, mock.Anything).Return([]ops.QueuedIngestionLog{item}, nil).Once()
	repo.On("ClaimQueuedIngestionLogs", mock.Anything, mock.Anything).Return([]ops.QueuedIngestionLog{}, nil)
	mockOps.On("BulkPlan", mock.Anything, mock.Anything, "abc123").Return([]ops.BulkGenerateChangeSetResult{{IngestionLogID: 1, Err: rejected}})
	mockMetrics.On("RecordChangeSetCreate", mock.Anything, false, int64(0))

	p := reconciler.NewIngestionLogProcessor(newIngestionLogProcessorTestLogger(), reconciler.Config{}, repo, mockOps, mockMetrics, nil)
	runBriefly(t, p.Start)

	mockOps.AssertCalled(t, "BulkPlan", mock.Anything, mock.Anything, "abc123")
	mockOps.AssertNotCalled(t, "RefreshDefaultBranch", mock.Anything)
}
