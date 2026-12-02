package reconciler_test

import (
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	pb "github.com/netboxlabs/diode/diode-server/gen/diode/v1/reconcilerpb"
	"github.com/netboxlabs/diode/diode-server/netboxdiodeplugin"
	pluginmocks "github.com/netboxlabs/diode/diode-server/netboxdiodeplugin/mocks"
	"github.com/netboxlabs/diode/diode-server/reconciler"
	"github.com/netboxlabs/diode/diode-server/reconciler/mocks"
	reconops "github.com/netboxlabs/diode/diode-server/reconciler/ops"
)

// newOpsWithBranch returns Ops whose default-branch cache holds branch (nil
// for main). The repository mock passes the dedup transaction through.
func newOpsWithBranch(t *testing.T, branch *netboxdiodeplugin.Branch, opts ...reconciler.OpsOption) (*reconciler.Ops, *mocks.Repository) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelWarn}))
	mockRepository := mocks.NewRepository(t)
	mockNetBoxClient := pluginmocks.NewNetBoxAPI(t)
	mockNetBoxClient.EXPECT().GetDefaultBranch(mock.Anything).Return(branch, nil)
	opsInstance := reconciler.NewOps(mockRepository, mockNetBoxClient, logger, nil, opts...)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	opsInstance.Start(ctx)
	waitForBranch(t, opsInstance, func(*netboxdiodeplugin.Branch) bool { return opsInstance.HasBranchLoaded() })
	require.True(t, opsInstance.HasBranchLoaded())

	expectDedupPassthrough(mockRepository)
	return opsInstance, mockRepository
}

// With SKIP_PREVIOUSLY_APPLIED_ENTITIES on, BulkMarkDuplicates is told to
// keep priors Diode already applied on the current default branch out of the
// requeue. A duplicate the repository did not requeue, whose prior is APPLIED
// or NO_CHANGES, is reported as skipped. A FAILED prior is still requeued,
// and an entity whose content changed has a new hash, so it is a new
// ingestion log, planned as usual.
func TestOpsBulkCreateIngestionLogsSkipPreviouslyApplied(t *testing.T) {
	entity := &diodepb.Entity{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: "site-1"}}}
	prior := func(id string, state pb.State) *pb.IngestionLog {
		return &pb.IngestionLog{Id: id, State: state, Entity: entity}
	}
	incoming := func(id string) *pb.IngestionLog {
		return &pb.IngestionLog{Id: id, State: pb.State_QUEUED, Entity: entity}
	}

	opsInstance, mockRepository := newOpsWithBranch(t, &netboxdiodeplugin.Branch{ID: "br123456"}, reconciler.WithSkipPreviouslyApplied(true))

	mockRepository.EXPECT().FindPriorIngestionLogsByEntityHashes(mock.Anything, mock.Anything).
		Return(map[string]*reconops.PriorIngestionLog{
			"hash-applied":    {ID: 10, IngestionLog: prior("applied", pb.State_APPLIED)},
			"hash-no-changes": {ID: 11, IngestionLog: prior("no-changes", pb.State_NO_CHANGES)},
			"hash-failed":     {ID: 12, IngestionLog: prior("failed", pb.State_FAILED)},
			"hash-open":       {ID: 13, IngestionLog: prior("open", pb.State_OPEN)},
		}, nil)
	mockRepository.EXPECT().BulkCreateIngestionLogs(mock.Anything, mock.Anything, mock.Anything, []string{"hash-changed"}).
		Return(map[string]int32{"in-changed": 20}, nil)
	mockRepository.EXPECT().BulkMarkDuplicates(mock.Anything,
		map[int32]int32{10: 1, 11: 1, 12: 1, 13: 1},
		reconops.DuplicatePolicy{SkipApplied: true, BranchID: "br123456"}).
		Return(map[int32]bool{10: false, 11: false, 12: true, 13: false}, nil)

	results, err := opsInstance.BulkCreateIngestionLogs(context.Background(),
		[]*pb.IngestionLog{incoming("in-applied"), incoming("in-no-changes"), incoming("in-failed"), incoming("in-open"), incoming("in-changed")},
		[][]byte{nil, nil, nil, nil, nil},
		[]string{"hash-applied", "hash-no-changes", "hash-failed", "hash-open", "hash-changed"})
	require.NoError(t, err)
	require.Len(t, results, 5)

	applied, noChanges, failed, open, changed := results[0], results[1], results[2], results[3], results[4]

	require.True(t, applied.WasDuplicate)
	require.True(t, applied.Skipped)
	require.False(t, applied.Requeued)
	require.Equal(t, pb.State_APPLIED, applied.IngestionLog.State)

	require.True(t, noChanges.Skipped)
	require.Equal(t, pb.State_NO_CHANGES, noChanges.IngestionLog.State)

	require.False(t, failed.Skipped)
	require.True(t, failed.Requeued)
	require.Equal(t, pb.State_QUEUED, failed.IngestionLog.State)

	require.False(t, open.Skipped, "an OPEN prior awaits review; it was never applied")
	require.False(t, open.Requeued)

	require.False(t, changed.WasDuplicate)
	require.False(t, changed.Skipped)
	require.Equal(t, int32(20), changed.ID)
}

// A prior the repository requeued is not skipped, even with the option on:
// its latest change set is on another branch than the current default one.
func TestOpsSkipPreviouslyAppliedRequeuedPriorIsNotSkipped(t *testing.T) {
	entity := &diodepb.Entity{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: "site-1"}}}
	opsInstance, mockRepository := newOpsWithBranch(t, nil, reconciler.WithSkipPreviouslyApplied(true))

	mockRepository.EXPECT().FindPriorIngestionLogsByEntityHashes(mock.Anything, []string{"hash-1"}).
		Return(map[string]*reconops.PriorIngestionLog{"hash-1": {ID: 10, IngestionLog: &pb.IngestionLog{Id: "p", State: pb.State_APPLIED, Entity: entity}}}, nil)
	mockRepository.EXPECT().BulkMarkDuplicates(mock.Anything, map[int32]int32{10: 1}, reconops.DuplicatePolicy{SkipApplied: true, BranchID: ""}).
		Return(map[int32]bool{10: true}, nil)

	results, err := opsInstance.BulkCreateIngestionLogs(context.Background(),
		[]*pb.IngestionLog{{Id: "new", Entity: entity}}, [][]byte{nil}, []string{"hash-1"})
	require.NoError(t, err)
	require.True(t, results[0].Requeued)
	require.False(t, results[0].Skipped)
	require.Equal(t, pb.State_QUEUED, results[0].IngestionLog.State)
}

// With the option off (the default), the policy never skips, so every
// APPLIED, FAILED or NO_CHANGES prior is requeued as before.
func TestOpsSkipPreviouslyAppliedOffByDefault(t *testing.T) {
	entity := &diodepb.Entity{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: "site-1"}}}
	opsInstance, mockRepository := newOpsWithBranch(t, &netboxdiodeplugin.Branch{ID: "br123456"})

	mockRepository.EXPECT().FindPriorIngestionLogsByEntityHashes(mock.Anything, []string{"hash-1"}).
		Return(map[string]*reconops.PriorIngestionLog{"hash-1": {ID: 10, IngestionLog: &pb.IngestionLog{Id: "p", State: pb.State_APPLIED, Entity: entity}}}, nil)
	mockRepository.EXPECT().BulkMarkDuplicates(mock.Anything, map[int32]int32{10: 1}, reconops.DuplicatePolicy{}).
		Return(map[int32]bool{10: true}, nil)

	results, err := opsInstance.BulkCreateIngestionLogs(context.Background(),
		[]*pb.IngestionLog{{Id: "new", Entity: entity}}, [][]byte{nil}, []string{"hash-1"})
	require.NoError(t, err)
	require.True(t, results[0].Requeued)
	require.False(t, results[0].Skipped)
}

// Until the default branch is known, Diode cannot tell whether a prior was
// applied on the branch it would plan on now, so it skips nothing.
func TestOpsSkipPreviouslyAppliedNeedsLoadedBranch(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelWarn}))
	entity := &diodepb.Entity{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: "site-1"}}}
	mockRepository := mocks.NewRepository(t)
	opsInstance := reconciler.NewOps(mockRepository, pluginmocks.NewNetBoxAPI(t), logger, nil, reconciler.WithSkipPreviouslyApplied(true))
	require.False(t, opsInstance.HasBranchLoaded())

	expectDedupPassthrough(mockRepository)
	mockRepository.EXPECT().FindPriorIngestionLogsByEntityHashes(mock.Anything, []string{"hash-1"}).
		Return(map[string]*reconops.PriorIngestionLog{"hash-1": {ID: 10, IngestionLog: &pb.IngestionLog{Id: "p", State: pb.State_APPLIED, Entity: entity}}}, nil)
	mockRepository.EXPECT().BulkMarkDuplicates(mock.Anything, map[int32]int32{10: 1}, reconops.DuplicatePolicy{}).
		Return(map[int32]bool{10: true}, nil)

	results, err := opsInstance.BulkCreateIngestionLogs(context.Background(),
		[]*pb.IngestionLog{{Id: "new", Entity: entity}}, [][]byte{nil}, []string{"hash-1"})
	require.NoError(t, err)
	require.False(t, results[0].Skipped)
}

// In-batch copies of a brand-new entity count against its fresh QUEUED row;
// they are duplicates but never skipped.
func TestOpsSkipPreviouslyAppliedInBatchCopiesAreNotSkipped(t *testing.T) {
	entity := &diodepb.Entity{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: "site-1"}}}
	opsInstance, mockRepository := newOpsWithBranch(t, nil, reconciler.WithSkipPreviouslyApplied(true))

	mockRepository.EXPECT().FindPriorIngestionLogsByEntityHashes(mock.Anything, []string{"hash-1"}).
		Return(map[string]*reconops.PriorIngestionLog{}, nil)
	mockRepository.EXPECT().BulkCreateIngestionLogs(mock.Anything, mock.Anything, mock.Anything, []string{"hash-1"}).
		Return(map[string]int32{"a": 30}, nil)
	mockRepository.EXPECT().BulkMarkDuplicates(mock.Anything, map[int32]int32{30: 1}, reconops.DuplicatePolicy{SkipApplied: true}).
		Return(map[int32]bool{30: false}, nil)

	results, err := opsInstance.BulkCreateIngestionLogs(context.Background(),
		[]*pb.IngestionLog{{Id: "a", State: pb.State_QUEUED, Entity: entity}, {Id: "b", State: pb.State_QUEUED, Entity: entity}},
		[][]byte{nil, nil}, []string{"hash-1", "hash-1"})
	require.NoError(t, err)
	require.False(t, results[0].Skipped)
	require.True(t, results[1].WasDuplicate)
	require.False(t, results[1].Skipped)
}

// The single-entity path follows the same policy.
func TestOpsCreateIngestionLogSkipPreviouslyApplied(t *testing.T) {
	entity := &diodepb.Entity{Entity: &diodepb.Entity_Site{Site: &diodepb.Site{Name: "site-1"}}}
	opsInstance, mockRepository := newOpsWithBranch(t, nil, reconciler.WithSkipPreviouslyApplied(true))

	mockRepository.EXPECT().FindPriorIngestionLogByEntityHash(mock.Anything, mock.AnythingOfType("string")).
		Return(int32Ptr(10), &pb.IngestionLog{Id: "p", State: pb.State_APPLIED, Entity: entity}, nil)
	mockRepository.EXPECT().BulkMarkDuplicates(mock.Anything, map[int32]int32{10: 1}, reconops.DuplicatePolicy{SkipApplied: true}).
		Return(map[int32]bool{10: false}, nil)

	result, err := opsInstance.CreateIngestionLog(context.Background(), &pb.IngestionLog{Id: "new", Entity: entity}, nil)
	require.NoError(t, err)
	require.True(t, result.WasDuplicate)
	require.True(t, result.Skipped)
	require.Equal(t, pb.State_APPLIED, result.IngestionLog.State)
}
