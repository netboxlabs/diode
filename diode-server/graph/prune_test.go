package graph_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/netboxlabs/diode/diode-server/graph"
)

func TestPruneSnapshotHistory(t *testing.T) {
	const batchSize = graph.PruneBatchSize
	ctx := context.Background()
	anyParams := mock.AnythingOfType("graph.PruneSnapshotSightingsParams")
	anyTime := mock.AnythingOfType("time.Time")

	t.Run("deletes in batches until a batch is not full, then empties the old table", func(t *testing.T) {
		repo := newRepo()
		svc := graph.NewService(repo, newTestLogger())
		var got graph.PruneSnapshotSightingsParams
		repo.EXPECT().PruneSnapshotSightings(ctx, anyParams).
			Run(func(_ context.Context, arg graph.PruneSnapshotSightingsParams) { got = arg }).
			Return(graph.PruneSnapshotSightingsResult{Locked: true, Deleted: batchSize}, nil).Once()
		repo.EXPECT().PruneSnapshotSightings(ctx, anyParams).
			Return(graph.PruneSnapshotSightingsResult{Locked: true, Deleted: 5}, nil).Once()
		var emptyCutoff time.Time
		repo.EXPECT().EmptyExpiredSnapshotMetadata(ctx, anyTime).
			Run(func(_ context.Context, olderThan time.Time) { emptyCutoff = olderThan }).
			Return(true, nil).Once()

		before := time.Now()
		result, err := svc.PruneSnapshotHistory(ctx, time.Hour)
		require.NoError(t, err)

		assert.Equal(t, graph.PruneResult{SightingsDeleted: batchSize + 5, MetadataEmptied: true}, result)
		assert.WithinDuration(t, before.Add(-time.Hour), got.OlderThan, time.Second)
		assert.Equal(t, got.OlderThan, emptyCutoff, "both steps use one cutoff")
		assert.Equal(t, int32(batchSize), got.BatchSize)
		repo.AssertExpectations(t)
	})

	t.Run("stops when another process holds the lock", func(t *testing.T) {
		repo := newRepo()
		svc := graph.NewService(repo, newTestLogger())
		repo.EXPECT().PruneSnapshotSightings(ctx, anyParams).
			Return(graph.PruneSnapshotSightingsResult{}, nil).Once()

		result, err := svc.PruneSnapshotHistory(ctx, time.Hour)
		require.NoError(t, err)
		assert.True(t, result.Skipped)
		repo.AssertNotCalled(t, "EmptyExpiredSnapshotMetadata", mock.Anything, mock.Anything)
	})

	t.Run("returns repository errors", func(t *testing.T) {
		boom := errors.New("connection reset")

		repo := newRepo()
		svc := graph.NewService(repo, newTestLogger())
		repo.EXPECT().PruneSnapshotSightings(ctx, anyParams).
			Return(graph.PruneSnapshotSightingsResult{}, boom).Once()
		_, err := svc.PruneSnapshotHistory(ctx, time.Hour)
		require.ErrorIs(t, err, boom)

		repo = newRepo()
		svc = graph.NewService(repo, newTestLogger())
		repo.EXPECT().PruneSnapshotSightings(ctx, anyParams).
			Return(graph.PruneSnapshotSightingsResult{Locked: true}, nil).Once()
		repo.EXPECT().EmptyExpiredSnapshotMetadata(ctx, anyTime).Return(false, boom).Once()
		_, err = svc.PruneSnapshotHistory(ctx, time.Hour)
		require.ErrorIs(t, err, boom)
	})

	t.Run("stops when the context ends", func(t *testing.T) {
		repo := newRepo()
		svc := graph.NewService(repo, newTestLogger())
		ctx, cancel := context.WithCancel(ctx)
		repo.EXPECT().PruneSnapshotSightings(ctx, anyParams).
			Run(func(context.Context, graph.PruneSnapshotSightingsParams) { cancel() }).
			Return(graph.PruneSnapshotSightingsResult{Locked: true, Deleted: batchSize}, nil).Once()

		result, err := svc.PruneSnapshotHistory(ctx, time.Hour)
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, int64(batchSize), result.SightingsDeleted)
		repo.AssertNotCalled(t, "EmptyExpiredSnapshotMetadata", mock.Anything, mock.Anything)
	})

	t.Run("rejects a retention that is not positive", func(t *testing.T) {
		svc := graph.NewService(newRepo(), newTestLogger())
		_, err := svc.PruneSnapshotHistory(ctx, 0)
		require.Error(t, err)
	})
}
