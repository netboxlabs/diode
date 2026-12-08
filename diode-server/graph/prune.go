package graph

import (
	"context"
	"fmt"
	"time"
)

// pruneBatchSize bounds the rows that one prune batch deletes, so that each
// batch is a short transaction.
const pruneBatchSize = 10000

// PruneResult reports what PruneSnapshotHistory deleted.
type PruneResult struct {
	// SightingsDeleted is the number of snapshot sightings deleted.
	SightingsDeleted int64
	// MetadataEmptied is true when the old graph_node_snapshot_metadata table
	// was emptied because all its rows had expired.
	MetadataEmptied bool
	// Skipped is true when another process was pruning, so this call stopped.
	Skipped bool
}

// PruneSnapshotHistory deletes snapshot history older than retention: the
// snapshot sightings created before then, in batches, until none is left, ctx
// ends, or another process holds the prune lock. It then empties the old
// graph_node_snapshot_metadata table if all its rows are older than retention.
// Snapshots are not deleted: an entity whose data returns to an earlier state
// reuses that snapshot.
func (s *Service) PruneSnapshotHistory(ctx context.Context, retention time.Duration) (PruneResult, error) {
	var total PruneResult
	if retention <= 0 {
		return total, fmt.Errorf("retention must be positive, got %s", retention)
	}
	olderThan := time.Now().Add(-retention)

	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		batch, err := s.repo.PruneSnapshotSightings(ctx, PruneSnapshotSightingsParams{
			OlderThan: olderThan,
			BatchSize: pruneBatchSize,
		})
		if err != nil {
			return total, fmt.Errorf("pruning snapshot sightings: %w", err)
		}
		if !batch.Locked {
			total.Skipped = true
			return total, nil
		}
		total.SightingsDeleted += batch.Deleted
		if batch.Deleted < pruneBatchSize {
			break
		}
	}

	emptied, err := s.repo.EmptyExpiredSnapshotMetadata(ctx, olderThan)
	if err != nil {
		return total, fmt.Errorf("emptying expired snapshot metadata: %w", err)
	}
	total.MetadataEmptied = emptied
	return total, nil
}
