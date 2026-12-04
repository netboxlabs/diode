package graph_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/graph"
	"github.com/netboxlabs/diode/diode-server/graph/mocks"
)

// deviceAtSite returns a device that refers to the shared site "site-1".
func deviceAtSite(name string) *diodepb.Entity {
	return &diodepb.Entity{Entity: &diodepb.Entity_Device{Device: &diodepb.Device{
		Name: ptrString(name),
		Site: &diodepb.Site{Name: "site-1"},
	}}}
}

// expectNewNodes makes every entity a new node and counts the node writes by type.
func expectNewNodes(ctx context.Context, repo *mocks.Repository) map[string]int {
	writes := map[string]int{}
	var nextID int64
	repo.EXPECT().FindNodeByContentHash(ctx, mock.AnythingOfType("graph.FindNodeByContentHashParams")).
		Return(graph.Node{}, graph.ErrNotFound)
	repo.EXPECT().UpsertNode(ctx, mock.AnythingOfType("graph.UpsertNodeParams")).
		RunAndReturn(func(_ context.Context, arg graph.UpsertNodeParams) (graph.Node, error) {
			writes[arg.NodeType]++
			nextID++
			return graph.Node{ID: nextID, ExternalID: arg.ExternalID, NodeType: arg.NodeType, Data: json.RawMessage(`{}`)}, nil
		})
	repo.EXPECT().FindLatestSnapshotByHash(ctx, mock.AnythingOfType("graph.FindLatestSnapshotByHashParams")).
		Return(graph.Snapshot{ID: 7}, nil)
	repo.EXPECT().InsertSnapshotMetadata(ctx, mock.AnythingOfType("graph.InsertSnapshotMetadataParams")).
		Return(graph.SnapshotMetadata{}, nil)
	return writes
}

func TestRequest_ReusesNestedNodesOfEarlierEntities(t *testing.T) {
	repo := newRepo()
	svc := graph.NewService(repo, newTestLogger())
	ctx := context.Background()

	writes := expectNewNodes(ctx, repo)
	var edges []graph.UpsertEdgeParams
	repo.EXPECT().UpsertEdge(ctx, mock.AnythingOfType("graph.UpsertEdgeParams")).
		Run(func(_ context.Context, arg graph.UpsertEdgeParams) { edges = append(edges, arg) }).
		Return(nil)

	req := svc.NewRequest(map[string]any{"run_id": "run-1"})
	first, err := req.UpsertEntity(ctx, deviceAtSite("dev-1"))
	require.NoError(t, err)
	second, err := req.UpsertEntity(ctx, deviceAtSite("dev-2"))
	require.NoError(t, err)

	assert.Equal(t, 2, writes["Device"])
	assert.Equal(t, 1, writes["Site"], "the second device must reuse the site of the first")

	// The second device is still linked to the shared site, in both directions.
	siteID := int64(2)
	var linked int
	for _, e := range edges {
		if (e.SourceNodeID == second.ID && e.TargetNodeID == siteID) || (e.SourceNodeID == siteID && e.TargetNodeID == second.ID) {
			linked++
		}
	}
	assert.Equal(t, 2, linked)
	assert.NotEqual(t, first.ID, second.ID)
}

func TestRequest_DoesNotReuseNodesOfARolledBackEntity(t *testing.T) {
	repo := newRepo()
	svc := graph.NewService(repo, newTestLogger())
	ctx := context.Background()

	writes := expectNewNodes(ctx, repo)
	boom := errors.New("edge insert failed")
	repo.EXPECT().UpsertEdge(ctx, mock.AnythingOfType("graph.UpsertEdgeParams")).Return(boom).Once()
	repo.EXPECT().UpsertEdge(ctx, mock.AnythingOfType("graph.UpsertEdgeParams")).Return(nil)

	req := svc.NewRequest(nil)
	_, err := req.UpsertEntity(ctx, deviceAtSite("dev-1"))
	require.ErrorIs(t, err, boom)
	_, err = req.UpsertEntity(ctx, deviceAtSite("dev-2"))
	require.NoError(t, err)

	assert.Equal(t, 2, writes["Site"], "the site write of the failed entity was rolled back, so it must be written again")
}

func TestRequest_SeparateRequestsDoNotShareNodes(t *testing.T) {
	repo := newRepo()
	svc := graph.NewService(repo, newTestLogger())
	ctx := context.Background()

	writes := expectNewNodes(ctx, repo)
	repo.EXPECT().UpsertEdge(ctx, mock.AnythingOfType("graph.UpsertEdgeParams")).Return(nil)

	_, err := svc.NewRequest(nil).UpsertEntity(ctx, deviceAtSite("dev-1"))
	require.NoError(t, err)
	_, err = svc.NewRequest(nil).UpsertEntity(ctx, deviceAtSite("dev-2"))
	require.NoError(t, err)

	assert.Equal(t, 2, writes["Site"])
}
