package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/netboxlabs/diode/diode-server/gen/dbstore/postgres"
	"github.com/netboxlabs/diode/diode-server/graph"
)

// Compile-time check that GraphRepository implements graph.Repository.
var _ graph.Repository = (*GraphRepository)(nil)

// GraphRepository is the postgres adapter for graph.Repository.
// It translates between domain types and SQLC-generated types.
type GraphRepository struct {
	pool    *pgxpool.Pool
	queries *postgres.Queries
}

// NewGraphRepository creates a new GraphRepository.
func NewGraphRepository(pool *pgxpool.Pool) *GraphRepository {
	return &GraphRepository{
		pool:    pool,
		queries: postgres.New(pool),
	}
}

// txKey is the context key for the transaction that InTx opened. It holds the
// pool, so a transaction joins only calls on a repository of the same pool.
type txKey struct{ pool *pgxpool.Pool }

// q returns the queries to run: in the transaction that InTx put in ctx, or
// directly on the pool.
func (r *GraphRepository) q(ctx context.Context) *postgres.Queries {
	if tx, ok := ctx.Value(txKey{r.pool}).(pgx.Tx); ok {
		return r.queries.WithTx(tx)
	}
	return r.queries
}

// InTx implements graph.Repository. A call inside a transaction that InTx
// already opened runs fn in that transaction.
func (r *GraphRepository) InTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if _, ok := ctx.Value(txKey{r.pool}).(pgx.Tx); ok {
		return fn(ctx)
	}
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		return fn(context.WithValue(ctx, txKey{r.pool}, tx))
	})
	if isTxConflict(err) {
		return fmt.Errorf("%w: %w", graph.ErrTxConflict, err)
	}
	return err
}

// SQLSTATE codes of the errors that abort a transaction which can be retried.
const (
	sqlStateSerializationFailure = "40001"
	sqlStateDeadlockDetected     = "40P01"
)

// isTxConflict reports whether err is a deadlock or a serialization failure.
func isTxConflict(err error) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	return pgErr.Code == sqlStateDeadlockDetected || pgErr.Code == sqlStateSerializationFailure
}

func toNode(n postgres.GraphNode) graph.Node {
	var lastSeen *time.Time
	if n.LastSeenTs.Valid {
		lastSeen = &n.LastSeenTs.Time
	}
	var contentHash *string
	if n.ContentHash.Valid {
		contentHash = &n.ContentHash.String
	}
	return graph.Node{
		ID:             n.ID,
		ExternalID:     n.ExternalID,
		NodeType:       n.NodeType,
		Data:           json.RawMessage(n.Data),
		DuplicateCount: n.DuplicateCount,
		CreatedAt:      n.CreatedAt.Time,
		UpdatedAt:      n.UpdatedAt.Time,
		LastSeenTs:     lastSeen,
		Metadata:       json.RawMessage(n.Metadata),
		ContentHash:    contentHash,
	}
}

func toNodes(nodes []postgres.GraphNode) []graph.Node {
	result := make([]graph.Node, len(nodes))
	for i, n := range nodes {
		result[i] = toNode(n)
	}
	return result
}

func toSnapshot(s postgres.GraphNodeSnapshot) graph.Snapshot {
	return graph.Snapshot{
		ID:             s.ID,
		NodeID:         s.NodeID,
		SnapshotData:   json.RawMessage(s.SnapshotData),
		SequenceNumber: s.SequenceNumber,
		CreatedAt:      s.CreatedAt.Time,
		DataHash:       s.DataHash,
	}
}

func toSnapshots(snapshots []postgres.GraphNodeSnapshot) []graph.Snapshot {
	result := make([]graph.Snapshot, len(snapshots))
	for i, s := range snapshots {
		result[i] = toSnapshot(s)
	}
	return result
}

func toOptionalPgText(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *s, Valid: true}
}

func wrapNotFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return graph.ErrNotFound
	}
	return err
}

// UpsertNode implements graph.Repository.
func (r *GraphRepository) UpsertNode(ctx context.Context, arg graph.UpsertNodeParams) (graph.Node, error) {
	result, err := r.q(ctx).UpsertGraphNode(ctx, postgres.UpsertGraphNodeParams{
		ExternalID:  arg.ExternalID,
		NodeType:    arg.NodeType,
		Data:        []byte(arg.Data),
		Metadata:    []byte(arg.Metadata),
		ContentHash: toOptionalPgText(arg.ContentHash),
	})
	if err != nil {
		return graph.Node{}, err
	}
	return toNode(result), nil
}

// UpdateNodeData implements graph.Repository.
func (r *GraphRepository) UpdateNodeData(ctx context.Context, arg graph.UpdateNodeDataParams) (graph.Node, error) {
	result, err := r.q(ctx).UpdateGraphNodeData(ctx, postgres.UpdateGraphNodeDataParams{
		NodeType:    arg.NodeType,
		ExternalID:  arg.ExternalID,
		Data:        []byte(arg.Data),
		Metadata:    []byte(arg.Metadata),
		ContentHash: toOptionalPgText(arg.ContentHash),
	})
	if err != nil {
		return graph.Node{}, wrapNotFound(err)
	}
	return toNode(result), nil
}

// UpdateNodeIfChanged implements graph.Repository.
func (r *GraphRepository) UpdateNodeIfChanged(ctx context.Context, arg graph.UpdateNodeIfChangedParams) (graph.Node, bool, error) {
	requestMetadata := arg.RequestMetadata
	if len(requestMetadata) == 0 {
		requestMetadata = json.RawMessage("{}")
	}
	result, err := r.q(ctx).UpdateGraphNodeIfChanged(ctx, postgres.UpdateGraphNodeIfChangedParams{
		NodeType:        arg.NodeType,
		ExternalID:      arg.ExternalID,
		Data:            []byte(arg.Data),
		Metadata:        []byte(arg.Metadata),
		RequestMetadata: []byte(requestMetadata),
		ContentHash:     toOptionalPgText(arg.ContentHash),
		CountSighting:   arg.CountSighting,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return graph.Node{}, false, nil
	}
	if err != nil {
		return graph.Node{}, false, err
	}
	return toNode(result), true, nil
}

// FindNode implements graph.Repository.
func (r *GraphRepository) FindNode(ctx context.Context, arg graph.FindNodeParams) (graph.Node, error) {
	result, err := r.q(ctx).FindGraphNode(ctx, postgres.FindGraphNodeParams{
		NodeType:   arg.NodeType,
		ExternalID: arg.ExternalID,
	})
	if err != nil {
		return graph.Node{}, wrapNotFound(err)
	}
	return toNode(result), nil
}

// UpsertEdge implements graph.Repository.
func (r *GraphRepository) UpsertEdge(ctx context.Context, arg graph.UpsertEdgeParams) error {
	return r.q(ctx).UpsertGraphEdge(ctx, postgres.UpsertGraphEdgeParams{
		SourceNodeID: arg.SourceNodeID,
		TargetNodeID: arg.TargetNodeID,
		EdgeType:     arg.EdgeType,
		Properties:   []byte(arg.Properties),
	})
}

// FindNodesByFieldMatch implements graph.Repository.
func (r *GraphRepository) FindNodesByFieldMatch(ctx context.Context, arg graph.FindNodesByFieldMatchParams) ([]graph.Node, error) {
	result, err := r.q(ctx).FindNodesByFieldMatch(ctx, postgres.FindNodesByFieldMatchParams{
		NodeType:    arg.NodeType,
		JsonField:   pgtype.Text{String: arg.JSONField, Valid: arg.JSONField != ""},
		FieldValue:  pgtype.Text{String: arg.FieldValue, Valid: arg.FieldValue != ""},
		NestedPath:  arg.NestedPath,
		NestedValue: pgtype.Text{String: arg.NestedValue, Valid: arg.NestedValue != ""},
		Offset:      arg.Offset,
		Limit:       arg.Limit,
	})
	if err != nil {
		return nil, err
	}
	return toNodes(result), nil
}

// GetNodesByType implements graph.Repository.
func (r *GraphRepository) GetNodesByType(ctx context.Context, arg graph.GetNodesByTypeParams) ([]graph.Node, error) {
	result, err := r.q(ctx).GetGraphNodesByType(ctx, postgres.GetGraphNodesByTypeParams{
		NodeType: arg.NodeType,
		Offset:   arg.Offset,
		Limit:    arg.Limit,
	})
	if err != nil {
		return nil, err
	}
	return toNodes(result), nil
}

// FindNodeByMetadata implements graph.Repository.
func (r *GraphRepository) FindNodeByMetadata(ctx context.Context, arg graph.FindNodeByMetadataParams) (graph.Node, error) {
	result, err := r.q(ctx).FindNodeByMetadata(ctx, postgres.FindNodeByMetadataParams{
		NodeType:       arg.NodeType,
		MetadataFilter: []byte(arg.MetadataFilter),
	})
	if err != nil {
		return graph.Node{}, wrapNotFound(err)
	}
	return toNode(result), nil
}

// FindNodeByContentHash implements graph.Repository.
func (r *GraphRepository) FindNodeByContentHash(ctx context.Context, arg graph.FindNodeByContentHashParams) (graph.Node, error) {
	result, err := r.q(ctx).FindNodeByContentHash(ctx, postgres.FindNodeByContentHashParams{
		NodeType:    arg.NodeType,
		ContentHash: pgtype.Text{String: arg.ContentHash, Valid: arg.ContentHash != ""},
	})
	if err != nil {
		return graph.Node{}, wrapNotFound(err)
	}
	return toNode(result), nil
}

// InsertSnapshot implements graph.Repository.
func (r *GraphRepository) InsertSnapshot(ctx context.Context, arg graph.InsertSnapshotParams) (graph.Snapshot, error) {
	result, err := r.q(ctx).InsertSnapshot(ctx, postgres.InsertSnapshotParams{
		NodeID:       arg.NodeID,
		SnapshotData: []byte(arg.SnapshotData),
		DataHash:     arg.DataHash,
	})
	if err != nil {
		return graph.Snapshot{}, err
	}
	return toSnapshot(result), nil
}

// FindLatestSnapshotByHash implements graph.Repository.
func (r *GraphRepository) FindLatestSnapshotByHash(ctx context.Context, arg graph.FindLatestSnapshotByHashParams) (graph.Snapshot, error) {
	result, err := r.q(ctx).FindLatestSnapshotByHash(ctx, postgres.FindLatestSnapshotByHashParams{
		NodeID:   arg.NodeID,
		DataHash: arg.DataHash,
	})
	if err != nil {
		return graph.Snapshot{}, wrapNotFound(err)
	}
	return toSnapshot(result), nil
}

// RecordSnapshotMetadata implements graph.Repository.
func (r *GraphRepository) RecordSnapshotMetadata(ctx context.Context, arg graph.RecordSnapshotMetadataParams) error {
	return r.q(ctx).RecordSnapshotMetadata(ctx, postgres.RecordSnapshotMetadataParams{
		SnapshotID: arg.SnapshotID,
		Metadata:   []byte(arg.Metadata),
	})
}

// GetLatestSnapshot implements graph.Repository.
func (r *GraphRepository) GetLatestSnapshot(ctx context.Context, nodeID int64) (graph.Snapshot, error) {
	result, err := r.q(ctx).GetLatestSnapshot(ctx, nodeID)
	if err != nil {
		return graph.Snapshot{}, wrapNotFound(err)
	}
	return toSnapshot(result), nil
}

// PruneSnapshotSightings implements graph.Repository. The batch runs in its
// own transaction that holds the prune advisory lock, so pods that share the
// database do not delete the same rows at the same time.
func (r *GraphRepository) PruneSnapshotSightings(ctx context.Context, arg graph.PruneSnapshotSightingsParams) (graph.PruneSnapshotSightingsResult, error) {
	var result graph.PruneSnapshotSightingsResult
	err := r.InTx(ctx, func(ctx context.Context) error {
		q := r.q(ctx)
		locked, err := q.TryLockSnapshotHistoryPrune(ctx)
		if err != nil || !locked {
			return err
		}
		result.Locked = true
		result.Deleted, err = q.DeleteExpiredSnapshotSightings(ctx, postgres.DeleteExpiredSnapshotSightingsParams{
			OlderThan: pgtype.Timestamptz{Time: arg.OlderThan, Valid: true},
			BatchSize: arg.BatchSize,
		})
		return err
	})
	if err != nil {
		return graph.PruneSnapshotSightingsResult{}, err
	}
	return result, nil
}

// emptyMetadataLockTimeout bounds the wait for the table lock that TRUNCATE
// needs. While TRUNCATE waits, it also holds up new readers of the table.
const emptyMetadataLockTimeout = "2s"

// EmptyExpiredSnapshotMetadata implements graph.Repository.
func (r *GraphRepository) EmptyExpiredSnapshotMetadata(ctx context.Context, olderThan time.Time) (bool, error) {
	var emptied bool
	err := r.InTx(ctx, func(ctx context.Context) error {
		q := r.q(ctx)
		locked, err := q.TryLockSnapshotHistoryPrune(ctx)
		if err != nil || !locked {
			return err
		}
		newest, err := q.GetNewestSnapshotMetadataCreatedAt(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // already empty
		}
		if err != nil {
			return err
		}
		if !newest.Time.Before(olderThan) {
			return nil
		}
		if err := q.SetLocalLockTimeout(ctx, emptyMetadataLockTimeout); err != nil {
			return err
		}
		if err := q.TruncateSnapshotMetadata(ctx); err != nil {
			return err
		}
		emptied = true
		return nil
	})
	if isLockNotAvailable(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return emptied, nil
}

// sqlStateLockNotAvailable is the SQLSTATE of a lock_timeout expiry.
const sqlStateLockNotAvailable = "55P03"

func isLockNotAvailable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == sqlStateLockNotAvailable
}

// nodeWithSnapshotFields is a common shape shared by GetNodeWithLatestSnapshotRow and ListNodesRow.
type nodeWithSnapshotFields struct {
	ID                int64
	ExternalID        string
	NodeType          string
	MatchingData      []byte
	DuplicateCount    int32
	LastSeenTs        pgtype.Timestamptz
	CreatedAt         pgtype.Timestamptz
	UpdatedAt         pgtype.Timestamptz
	Metadata          []byte
	SnapshotData      []byte
	SequenceNumber    int32
	SnapshotCreatedAt pgtype.Timestamptz
	SnapshotMetadata  []byte
}

func toNodeWithLatestSnapshot(r nodeWithSnapshotFields) graph.NodeWithLatestSnapshot {
	var lastSeen *time.Time
	if r.LastSeenTs.Valid {
		lastSeen = &r.LastSeenTs.Time
	}
	var snapshotCreatedAt *time.Time
	if r.SnapshotCreatedAt.Valid {
		snapshotCreatedAt = &r.SnapshotCreatedAt.Time
	}
	var snapshotMetadata json.RawMessage
	if len(r.SnapshotMetadata) > 0 {
		snapshotMetadata = json.RawMessage(r.SnapshotMetadata)
	}
	return graph.NodeWithLatestSnapshot{
		ID:                r.ID,
		ExternalID:        r.ExternalID,
		NodeType:          r.NodeType,
		MatchingData:      json.RawMessage(r.MatchingData),
		DuplicateCount:    r.DuplicateCount,
		LastSeenTs:        lastSeen,
		CreatedAt:         r.CreatedAt.Time,
		UpdatedAt:         r.UpdatedAt.Time,
		Metadata:          json.RawMessage(r.Metadata),
		SnapshotData:      json.RawMessage(r.SnapshotData),
		SequenceNumber:    r.SequenceNumber,
		SnapshotCreatedAt: snapshotCreatedAt,
		SnapshotMetadata:  snapshotMetadata,
	}
}

// GetNodeWithLatestSnapshot implements graph.Repository.
func (r *GraphRepository) GetNodeWithLatestSnapshot(ctx context.Context, arg graph.GetNodeWithLatestSnapshotParams) (graph.NodeWithLatestSnapshot, error) {
	result, err := r.q(ctx).GetNodeWithLatestSnapshot(ctx, postgres.GetNodeWithLatestSnapshotParams{
		NodeType:   arg.NodeType,
		ExternalID: arg.ExternalID,
	})
	if err != nil {
		return graph.NodeWithLatestSnapshot{}, wrapNotFound(err)
	}
	return toNodeWithLatestSnapshot(nodeWithSnapshotFields{
		ID:                result.ID,
		ExternalID:        result.ExternalID,
		NodeType:          result.NodeType,
		MatchingData:      result.MatchingData,
		DuplicateCount:    result.DuplicateCount,
		LastSeenTs:        result.LastSeenTs,
		CreatedAt:         result.CreatedAt,
		UpdatedAt:         result.UpdatedAt,
		Metadata:          result.Metadata,
		SnapshotData:      result.SnapshotData,
		SequenceNumber:    result.SequenceNumber,
		SnapshotCreatedAt: result.SnapshotCreatedAt,
	}), nil
}

// ListNodes implements graph.Repository.
func (r *GraphRepository) ListNodes(ctx context.Context, arg graph.ListNodesParams) ([]graph.NodeWithLatestSnapshot, error) {
	rows, err := r.q(ctx).ListNodes(ctx, postgres.ListNodesParams{
		NodeTypes: arg.NodeTypes,
		Limit:     arg.Limit,
		Offset:    arg.Offset,
	})
	if err != nil {
		return nil, err
	}
	result := make([]graph.NodeWithLatestSnapshot, len(rows))
	for i, row := range rows {
		result[i] = toNodeWithLatestSnapshot(nodeWithSnapshotFields{
			ID:                row.ID,
			ExternalID:        row.ExternalID,
			NodeType:          row.NodeType,
			MatchingData:      row.MatchingData,
			DuplicateCount:    row.DuplicateCount,
			LastSeenTs:        row.LastSeenTs,
			CreatedAt:         row.CreatedAt,
			UpdatedAt:         row.UpdatedAt,
			Metadata:          row.Metadata,
			SnapshotData:      row.SnapshotData,
			SequenceNumber:    row.SequenceNumber,
			SnapshotCreatedAt: row.SnapshotCreatedAt,
		})
	}
	return result, nil
}

// ListNodesBySnapshotMetadata implements graph.Repository.
func (r *GraphRepository) ListNodesBySnapshotMetadata(ctx context.Context, arg graph.ListNodesBySnapshotMetadataParams) ([]graph.NodeWithLatestSnapshot, error) {
	rows, err := r.q(ctx).ListNodesBySnapshotMetadata(ctx, postgres.ListNodesBySnapshotMetadataParams{
		MetadataFilter: []byte(arg.MetadataFilter),
		NodeTypes:      arg.NodeTypes,
		Limit:          arg.Limit,
		Offset:         arg.Offset,
	})
	if err != nil {
		return nil, err
	}
	result := make([]graph.NodeWithLatestSnapshot, len(rows))
	for i, row := range rows {
		result[i] = toNodeWithLatestSnapshot(nodeWithSnapshotFields{
			ID:                row.ID,
			ExternalID:        row.ExternalID,
			NodeType:          row.NodeType,
			MatchingData:      row.MatchingData,
			DuplicateCount:    row.DuplicateCount,
			LastSeenTs:        row.LastSeenTs,
			CreatedAt:         row.CreatedAt,
			UpdatedAt:         row.UpdatedAt,
			Metadata:          row.Metadata,
			SnapshotData:      row.SnapshotData,
			SequenceNumber:    row.SequenceNumber,
			SnapshotCreatedAt: row.SnapshotCreatedAt,
			SnapshotMetadata:  row.SnapshotMetadata,
		})
	}
	return result, nil
}

// GetSnapshotsByNode implements graph.Repository.
func (r *GraphRepository) GetSnapshotsByNode(ctx context.Context, arg graph.GetSnapshotsByNodeParams) ([]graph.Snapshot, error) {
	result, err := r.q(ctx).GetSnapshotsByNode(ctx, postgres.GetSnapshotsByNodeParams{
		NodeID: arg.NodeID,
		Offset: arg.Offset,
		Limit:  arg.Limit,
	})
	if err != nil {
		return nil, err
	}
	return toSnapshots(result), nil
}
