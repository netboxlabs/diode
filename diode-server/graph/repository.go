package graph

import (
	"context"
	"time"
)

// Transactor runs work in one database transaction.
type Transactor interface {
	// InTx runs fn in one transaction. Repository calls made with the context
	// that fn receives join that transaction. InTx commits when fn returns nil
	// and rolls back otherwise. A deadlock or serialization failure is returned
	// wrapped in ErrTxConflict.
	InTx(ctx context.Context, fn func(ctx context.Context) error) error
}

// NodeWriter persists node mutations.
type NodeWriter interface {
	UpsertNode(ctx context.Context, arg UpsertNodeParams) (Node, error)
	UpdateNodeData(ctx context.Context, arg UpdateNodeDataParams) (Node, error)
	// UpdateNodeIfChanged updates an existing node only when the write changes
	// it, or when its last_seen_ts is due for a refresh. It reports false, and
	// a zero Node, when it wrote nothing.
	UpdateNodeIfChanged(ctx context.Context, arg UpdateNodeIfChangedParams) (Node, bool, error)
}

// NodeReader queries nodes.
type NodeReader interface {
	FindNode(ctx context.Context, arg FindNodeParams) (Node, error)
	FindNodesByFieldMatch(ctx context.Context, arg FindNodesByFieldMatchParams) ([]Node, error)
	GetNodesByType(ctx context.Context, arg GetNodesByTypeParams) ([]Node, error)
	FindNodeByMetadata(ctx context.Context, arg FindNodeByMetadataParams) (Node, error)
	FindNodeByContentHash(ctx context.Context, arg FindNodeByContentHashParams) (Node, error)
	ListNodes(ctx context.Context, arg ListNodesParams) ([]NodeWithLatestSnapshot, error)
	ListNodesBySnapshotMetadata(ctx context.Context, arg ListNodesBySnapshotMetadataParams) ([]NodeWithLatestSnapshot, error)
}

// EdgeWriter persists edge mutations.
type EdgeWriter interface {
	UpsertEdge(ctx context.Context, arg UpsertEdgeParams) error
}

// SnapshotWriter persists snapshot mutations.
type SnapshotWriter interface {
	InsertSnapshot(ctx context.Context, arg InsertSnapshotParams) (Snapshot, error)
	// RecordSnapshotMetadata records that an ingestion saw a snapshot with
	// this metadata. A repeat of the same pair does not add a row.
	RecordSnapshotMetadata(ctx context.Context, arg RecordSnapshotMetadataParams) error
}

// SnapshotPruner deletes expired snapshot history. Only one process prunes
// at a time: a call made while another process holds the prune lock deletes
// nothing.
type SnapshotPruner interface {
	// PruneSnapshotSightings deletes one batch of snapshot sightings created
	// before OlderThan. Locked is false when another process held the lock.
	PruneSnapshotSightings(ctx context.Context, arg PruneSnapshotSightingsParams) (PruneSnapshotSightingsResult, error)
	// EmptyExpiredSnapshotMetadata empties the old graph_node_snapshot_metadata
	// table when its newest row was created before olderThan. It reports
	// whether it emptied the table. When the table lock is not free at once,
	// it does nothing and returns false, so that a later call tries again.
	EmptyExpiredSnapshotMetadata(ctx context.Context, olderThan time.Time) (bool, error)
}

// SnapshotReader queries snapshots.
type SnapshotReader interface {
	GetLatestSnapshot(ctx context.Context, nodeID int64) (Snapshot, error)
	GetNodeWithLatestSnapshot(ctx context.Context, arg GetNodeWithLatestSnapshotParams) (NodeWithLatestSnapshot, error)
	GetSnapshotsByNode(ctx context.Context, arg GetSnapshotsByNodeParams) ([]Snapshot, error)
	FindLatestSnapshotByHash(ctx context.Context, arg FindLatestSnapshotByHashParams) (Snapshot, error)
}

// Repository composes all graph database operations.
// The adapter in dbstore/postgres/graph_repository.go translates between
// these domain types and SQLC-generated types.
type Repository interface {
	Transactor
	NodeWriter
	NodeReader
	EdgeWriter
	SnapshotWriter
	SnapshotReader
	SnapshotPruner
}
