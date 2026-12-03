package graph_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/graph"
	"github.com/netboxlabs/diode/diode-server/graph/mocks"
	"github.com/netboxlabs/diode/diode-server/matching"
)

// fakeMatcher finds no matches and counts cache resets.
type fakeMatcher struct{ resets int }

func (f *fakeMatcher) FindMatches(context.Context, *diodepb.Entity) ([]matching.MatchResult, error) {
	return nil, nil
}

func (f *fakeMatcher) FindBestMatch(context.Context, *diodepb.Entity) (*matching.MatchResult, error) {
	return nil, nil
}

func (f *fakeMatcher) GetMatchingRule(string) (*matching.EntityMatchingRule, error) { return nil, nil }

func (f *fakeMatcher) UpdateMatchingRule(string, *matching.EntityMatchingRule) error { return nil }

func (f *fakeMatcher) ResetCache() { f.resets++ }

const matchedDeviceID = "device-123"

// matchedDeviceEntity returns a device whose source_match.diode_id names an existing node.
func matchedDeviceEntity(t *testing.T) *diodepb.Entity {
	t.Helper()
	metadata, err := structpb.NewStruct(map[string]any{
		"source_match": map[string]any{"diode_id": matchedDeviceID},
	})
	require.NoError(t, err)
	return &diodepb.Entity{Entity: &diodepb.Entity_Device{Device: &diodepb.Device{
		Name:     ptrString("test-device"),
		Metadata: metadata,
	}}}
}

func existingDeviceNode() graph.Node {
	return graph.Node{
		ID:             1,
		ExternalID:     matchedDeviceID,
		NodeType:       "Device",
		Data:           json.RawMessage(`{"device": {"name": "test-device"}}`),
		DuplicateCount: 5,
	}
}

// expectMatchedDeviceReads sets the reads that resolve the matched device and
// reuse its snapshot.
func expectMatchedDeviceReads(ctx context.Context, repo *mocks.Repository) {
	repo.EXPECT().FindNode(ctx, graph.FindNodeParams{NodeType: "Device", ExternalID: matchedDeviceID}).
		Return(existingDeviceNode(), nil)
	repo.EXPECT().FindLatestSnapshotByHash(ctx, mock.AnythingOfType("graph.FindLatestSnapshotByHashParams")).
		Return(graph.Snapshot{ID: 7, NodeID: 1}, nil)
	repo.EXPECT().InsertSnapshotMetadata(ctx, mock.AnythingOfType("graph.InsertSnapshotMetadataParams")).
		Return(graph.SnapshotMetadata{}, nil)
}

func TestUpsertEntity_UnchangedMatchedNodeIsNotWritten(t *testing.T) {
	repo := newRepo()
	gb := graph.NewService(repo, newTestLogger())
	ctx := context.Background()

	expectMatchedDeviceReads(ctx, repo)
	var got graph.UpdateNodeIfChangedParams
	repo.EXPECT().UpdateNodeIfChanged(ctx, mock.AnythingOfType("graph.UpdateNodeIfChangedParams")).
		Run(func(_ context.Context, arg graph.UpdateNodeIfChangedParams) { got = arg }).
		Return(graph.Node{}, false, nil).Once()

	node, err := gb.UpsertEntity(ctx, matchedDeviceEntity(t), map[string]any{"run_id": "run-1"})
	require.NoError(t, err)

	// The node falls back to the existing row, and nothing is queued for propagation.
	assert.Equal(t, int64(1), node.ID)
	assert.Equal(t, int32(5), node.DuplicateCount)
	assert.Empty(t, gb.TestUpdatedNodes())

	// The first sighting in the request counts, and the request-level run_id
	// stays out of the entity-level metadata that decides a change.
	assert.True(t, got.CountSighting)
	assert.JSONEq(t, `{"run_id": "run-1"}`, string(got.RequestMetadata))
	assert.JSONEq(t, `{"source_match": {"diode_id": "device-123"}}`, string(got.Metadata))

	repo.AssertNotCalled(t, "UpsertNode", mock.Anything, mock.Anything)
	repo.AssertNotCalled(t, "UpdateNodeData", mock.Anything, mock.Anything)
	repo.AssertExpectations(t)
}

func TestUpsertEntity_ChangedMatchedNodeIsTrackedForPropagation(t *testing.T) {
	repo := newRepo()
	gb := graph.NewService(repo, newTestLogger())
	ctx := context.Background()

	expectMatchedDeviceReads(ctx, repo)
	changed := existingDeviceNode()
	changed.Data = json.RawMessage(`{"device": {"name": "test-device", "serial": "abc"}}`)
	changed.DuplicateCount = 6
	repo.EXPECT().UpdateNodeIfChanged(ctx, mock.AnythingOfType("graph.UpdateNodeIfChangedParams")).
		Return(changed, true, nil).Once()

	node, err := gb.UpsertEntity(ctx, matchedDeviceEntity(t))
	require.NoError(t, err)

	assert.Equal(t, int32(6), node.DuplicateCount)
	assert.Contains(t, gb.TestUpdatedNodes(), "Device:"+matchedDeviceID)
	repo.AssertExpectations(t)
}

func TestUpsertEntity_LastSeenRefreshIsNotTrackedForPropagation(t *testing.T) {
	repo := newRepo()
	gb := graph.NewService(repo, newTestLogger())
	ctx := context.Background()

	expectMatchedDeviceReads(ctx, repo)
	refreshed := existingDeviceNode()
	refreshed.DuplicateCount = 6
	repo.EXPECT().UpdateNodeIfChanged(ctx, mock.AnythingOfType("graph.UpdateNodeIfChangedParams")).
		Return(refreshed, true, nil).Once()

	_, err := gb.UpsertEntity(ctx, matchedDeviceEntity(t))
	require.NoError(t, err)

	// The row was written for the hourly refresh, but its data did not change.
	assert.Empty(t, gb.TestUpdatedNodes())
	repo.AssertExpectations(t)
}

func TestUpsertEntity_RetriesOnceOnTxConflict(t *testing.T) {
	repo := new(mocks.Repository)
	matcher := &fakeMatcher{}
	gb := graph.NewService(repo, newTestLogger(), graph.WithEntityMatcher(matcher))
	ctx := context.Background()

	conflict := fmt.Errorf("%w: deadlock detected", graph.ErrTxConflict)
	repo.EXPECT().InTx(ctx, mock.Anything).Return(conflict).Once()
	repo.EXPECT().InTx(ctx, mock.Anything).
		RunAndReturn(func(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }).Once()
	expectMatchedDeviceReads(ctx, repo)
	repo.EXPECT().UpdateNodeIfChanged(ctx, mock.AnythingOfType("graph.UpdateNodeIfChangedParams")).
		Return(graph.Node{}, false, nil).Once()

	node, err := gb.UpsertEntity(ctx, matchedDeviceEntity(t))
	require.NoError(t, err)
	assert.Equal(t, int64(1), node.ID)
	assert.Equal(t, 1, matcher.resets, "a rolled-back attempt must reset the matcher cache")
	repo.AssertExpectations(t)
}

func TestUpsertEntity_GivesUpAfterSecondTxConflict(t *testing.T) {
	repo := new(mocks.Repository)
	matcher := &fakeMatcher{}
	gb := graph.NewService(repo, newTestLogger(), graph.WithEntityMatcher(matcher))
	ctx := context.Background()

	conflict := fmt.Errorf("%w: deadlock detected", graph.ErrTxConflict)
	repo.EXPECT().InTx(ctx, mock.Anything).Return(conflict).Twice()

	_, err := gb.UpsertEntity(ctx, matchedDeviceEntity(t))
	require.ErrorIs(t, err, graph.ErrTxConflict)
	assert.Equal(t, 2, matcher.resets)
	repo.AssertExpectations(t)
}

func TestUpsertEntity_DoesNotRetryOtherErrors(t *testing.T) {
	repo := new(mocks.Repository)
	matcher := &fakeMatcher{}
	gb := graph.NewService(repo, newTestLogger(), graph.WithEntityMatcher(matcher))
	ctx := context.Background()

	boom := errors.New("connection reset")
	repo.EXPECT().InTx(ctx, mock.Anything).Return(boom).Once()

	_, err := gb.UpsertEntity(ctx, matchedDeviceEntity(t))
	require.ErrorIs(t, err, boom)
	assert.Equal(t, 1, matcher.resets)
	repo.AssertExpectations(t)
}

func TestUpsertEntity_SnapshotErrorFailsTheEntity(t *testing.T) {
	repo := newRepo()
	gb := graph.NewService(repo, newTestLogger())
	ctx := context.Background()

	repo.EXPECT().FindNode(ctx, graph.FindNodeParams{NodeType: "Device", ExternalID: matchedDeviceID}).
		Return(existingDeviceNode(), nil)
	repo.EXPECT().UpdateNodeIfChanged(ctx, mock.AnythingOfType("graph.UpdateNodeIfChangedParams")).
		Return(graph.Node{}, false, nil).Once()
	boom := errors.New("insert failed")
	repo.EXPECT().FindLatestSnapshotByHash(ctx, mock.AnythingOfType("graph.FindLatestSnapshotByHashParams")).
		Return(graph.Snapshot{}, boom).Once()

	_, err := gb.UpsertEntity(ctx, matchedDeviceEntity(t))
	require.ErrorIs(t, err, boom)
	repo.AssertExpectations(t)
}

func TestUpsertEntity_EdgeErrorFailsTheEntity(t *testing.T) {
	repo := newRepo()
	gb := graph.NewService(repo, newTestLogger())
	ctx := context.Background()

	entity := &diodepb.Entity{Entity: &diodepb.Entity_Device{Device: &diodepb.Device{
		Name: ptrString("test-device"),
		Site: &diodepb.Site{Name: "test-site"},
	}}}

	repo.EXPECT().FindNodeByContentHash(ctx, mock.AnythingOfType("graph.FindNodeByContentHashParams")).
		Return(graph.Node{}, graph.ErrNotFound)
	repo.EXPECT().UpsertNode(ctx, mock.AnythingOfType("graph.UpsertNodeParams")).
		RunAndReturn(func(_ context.Context, arg graph.UpsertNodeParams) (graph.Node, error) {
			id := int64(1)
			if arg.NodeType == "Site" {
				id = 2
			}
			return graph.Node{ID: id, ExternalID: arg.ExternalID, NodeType: arg.NodeType, Data: json.RawMessage(`{}`)}, nil
		})
	repo.EXPECT().FindLatestSnapshotByHash(ctx, mock.AnythingOfType("graph.FindLatestSnapshotByHashParams")).
		Return(graph.Snapshot{ID: 7}, nil)
	repo.EXPECT().InsertSnapshotMetadata(ctx, mock.AnythingOfType("graph.InsertSnapshotMetadataParams")).
		Return(graph.SnapshotMetadata{}, nil)
	boom := errors.New("edge insert failed")
	repo.EXPECT().UpsertEdge(ctx, mock.AnythingOfType("graph.UpsertEdgeParams")).Return(boom).Once()

	_, err := gb.UpsertEntity(ctx, entity)
	require.ErrorIs(t, err, boom)
}
