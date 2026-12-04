package graph

//go:generate go run ../cmd/protograph -proto=../../diode-proto/diode/v1/ingester.proto -output=../gen/protograph/entity_mappings.go

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/netboxlabs/diode/diode-server/entityhash"
	"github.com/netboxlabs/diode/diode-server/gen/diode/v1/diodepb"
	"github.com/netboxlabs/diode/diode-server/matching"
)

const (
	// DefaultSnapshotRetentionDays is the default snapshot retention period in days.
	// 0 means no pruning (retain all snapshots).
	DefaultSnapshotRetentionDays = 0
	// ContentHashMatchConfidence is the confidence score for content hash matches
	ContentHashMatchConfidence = 0.9

	// DefaultListLimit is used when the caller does not specify a limit.
	DefaultListLimit = 100
	// MaxListLimit is the maximum number of nodes that can be returned in a single ListEntities call.
	MaxListLimit = 1000

	// maxUpsertAttempts bounds how often UpsertEntity runs an entity whose
	// transaction the database aborted with a deadlock or serialization failure.
	maxUpsertAttempts = 2
)

// EntityStore persists and queries entities in the graph.
type EntityStore interface {
	UpsertEntity(ctx context.Context, entity *diodepb.Entity, requestMetadata ...map[string]any) (*Node, error)
	ListEntities(ctx context.Context, params ListNodesParams) ([]NodeWithLatestSnapshot, error)
}

// Compile-time check that Service implements EntityStore.
var _ EntityStore = (*Service)(nil)

// Service handles extraction and persistence of entity relationships.
// A Service is not safe for concurrent use; each goroutine should use its own
// instance, or calls to UpsertEntity must be serialized.
type Service struct {
	repo                  Repository
	logger                *slog.Logger
	nodeCache             map[string]*Node       // Cache for deduplication: "nodeType:externalID" -> *Node
	entityMatcher         matching.EntityMatcher // Confidence-based entity matcher
	updatedNodes          map[string]*Node       // Track nodes that were updated during processing
	seenInThisRequest     map[string]bool        // Track which nodes have been seen in this ingestion request
	matchingConfig        *matching.Config       // Entity matching configuration for extracting attributes
	snapshotRetentionDays int                    // Snapshot retention period in days (0 = no pruning)
	requestMetadata       map[string]any         // Request-level metadata (e.g. run_id) merged into entity metadata
	requestNodes          map[string]*Node       // Nodes committed earlier in the current Request: "nodeType:contentHash" -> *Node
}

// Option configures a Service.
type Option func(*Service)

// WithEntityMatcher sets the entity matcher for confidence-based matching.
func WithEntityMatcher(matcher matching.EntityMatcher) Option {
	return func(s *Service) { s.entityMatcher = matcher }
}

// WithMatchingConfig sets the entity matching configuration.
func WithMatchingConfig(config *matching.Config) Option {
	return func(s *Service) { s.matchingConfig = config }
}

// WithSnapshotRetentionDays sets the snapshot retention period in days.
// Snapshots older than this are pruned, except the latest per node is always kept.
// Values <= 0 are ignored (the default of 0 = no pruning is used).
func WithSnapshotRetentionDays(days int) Option {
	return func(s *Service) {
		if days > 0 {
			s.snapshotRetentionDays = days
		}
	}
}

// NewService creates a new Service instance.
func NewService(repo Repository, logger *slog.Logger, opts ...Option) *Service {
	s := &Service{
		repo:                  repo,
		logger:                logger,
		nodeCache:             make(map[string]*Node),
		updatedNodes:          make(map[string]*Node),
		seenInThisRequest:     make(map[string]bool),
		snapshotRetentionDays: DefaultSnapshotRetentionDays,
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// UpsertEntity processes an entity and creates/updates its graph representation recursively.
// All writes for the entity run in one transaction: they are all kept, or none is.
// A transaction that the database aborts with a deadlock or serialization
// failure is run again once. To upsert the entities of one ingestion request,
// use NewRequest, so that the nodes they share are processed once.
func (s *Service) UpsertEntity(ctx context.Context, entity *diodepb.Entity, requestMetadata ...map[string]any) (*Node, error) {
	var metadata map[string]any
	if len(requestMetadata) > 0 {
		metadata = requestMetadata[0]
	}
	return s.NewRequest(metadata).UpsertEntity(ctx, entity)
}

// upsertEntity upserts one entity of req, retrying once on a transaction conflict.
func (s *Service) upsertEntity(ctx context.Context, req *Request, entity *diodepb.Entity) (*Node, error) {
	if entity == nil || entity.GetEntity() == nil {
		return nil, fmt.Errorf("entity or entity content is nil")
	}

	s.requestMetadata = req.metadata
	s.requestNodes = req.nodes
	defer func() { s.requestNodes = nil }()

	var err error
	for attempt := 1; attempt <= maxUpsertAttempts; attempt++ {
		var rootNode *Node
		rootNode, err = s.upsertEntityInTx(ctx, entity)
		if err == nil {
			// The entity's nodes are committed now, so later entities of the
			// request can reuse them.
			maps.Copy(req.nodes, s.nodeCache)
			return rootNode, nil
		}
		// Match results read in the rolled-back transaction can name nodes
		// that it created, so they must not be reused.
		s.resetMatcherCache()
		if !errors.Is(err, ErrTxConflict) {
			break
		}
		s.logger.Debug("entity upsert hit a transaction conflict", "attempt", attempt, "error", err)
	}
	return nil, err
}

// upsertEntityInTx processes the entity tree and propagates node updates in one transaction.
func (s *Service) upsertEntityInTx(ctx context.Context, entity *diodepb.Entity) (*Node, error) {
	var rootNode *Node
	err := s.repo.InTx(ctx, func(ctx context.Context) error {
		// Clear caches for each attempt, so that a retry starts clean
		s.nodeCache = make(map[string]*Node)
		s.updatedNodes = make(map[string]*Node)
		s.seenInThisRequest = make(map[string]bool)

		// Recursively process the entire entity tree
		node, err := s.processEntityRecursively(ctx, entity)
		if err != nil {
			return fmt.Errorf("processing entity tree: %w", err)
		}

		// Propagate updates to dependent nodes
		if err := s.propagateNodeUpdates(ctx); err != nil {
			return fmt.Errorf("propagating node updates: %w", err)
		}

		rootNode = node
		return nil
	})
	if err != nil {
		return nil, err
	}

	s.logger.Debug("entity upserted",
		"root_node_type", rootNode.NodeType,
		"root_external_id", rootNode.ExternalID,
		"total_nodes_processed", len(s.nodeCache),
		"nodes_updated", len(s.updatedNodes))

	return rootNode, nil
}

// resetMatcherCache drops the cached match results of the entity matcher, if one is set.
func (s *Service) resetMatcherCache() {
	if s.entityMatcher != nil {
		s.entityMatcher.ResetCache()
	}
}

// ListEntities returns a paginated list of entities with optional filtering.
// When MetadataFilter is provided, uses a GIN-indexed query on snapshot metadata.
func (s *Service) ListEntities(ctx context.Context, params ListNodesParams) ([]NodeWithLatestSnapshot, error) {
	if params.Limit <= 0 {
		params.Limit = DefaultListLimit
	} else if params.Limit > MaxListLimit {
		params.Limit = MaxListLimit
	}

	if isNonEmptyJSON(params.MetadataFilter) {
		return s.repo.ListNodesBySnapshotMetadata(ctx, ListNodesBySnapshotMetadataParams{
			MetadataFilter: params.MetadataFilter,
			NodeTypes:      params.NodeTypes,
			Limit:          params.Limit,
			Offset:         params.Offset,
		})
	}

	return s.repo.ListNodes(ctx, params)
}

// isNonEmptyJSON returns true if raw is valid JSON with at least one key.
func isNonEmptyJSON(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return false
	}
	return len(m) > 0
}

// GetCompleteNodeData retrieves a node with its complete entity data by combining matching data and latest snapshot.
func (s *Service) GetCompleteNodeData(ctx context.Context, nodeType, externalID string) (*CompleteNodeData, error) {
	// Get the node with its latest snapshot in a single query
	nodeWithSnapshot, err := s.repo.GetNodeWithLatestSnapshot(ctx, GetNodeWithLatestSnapshotParams{
		NodeType:   nodeType,
		ExternalID: externalID,
	})
	if err != nil {
		return nil, fmt.Errorf("getting node with latest snapshot: %w", err)
	}

	result := &CompleteNodeData{
		ID:             nodeWithSnapshot.ID,
		ExternalID:     nodeWithSnapshot.ExternalID,
		NodeType:       nodeWithSnapshot.NodeType,
		MatchingData:   nodeWithSnapshot.MatchingData,
		DuplicateCount: nodeWithSnapshot.DuplicateCount,
		CreatedAt:      nodeWithSnapshot.CreatedAt,
		UpdatedAt:      nodeWithSnapshot.UpdatedAt,
	}

	// Check if we have snapshot data
	if len(nodeWithSnapshot.SnapshotData) > 0 {
		result.CompleteData = nodeWithSnapshot.SnapshotData
		result.SnapshotSequenceNumber = &nodeWithSnapshot.SequenceNumber
		result.SnapshotCreatedAt = nodeWithSnapshot.SnapshotCreatedAt
	} else {
		// No snapshot available, use matching data as fallback
		result.CompleteData = nodeWithSnapshot.MatchingData
		s.logger.Warn("no snapshot available for node, using matching data as complete data",
			"node_type", nodeType,
			"external_id", externalID)
	}

	return result, nil
}

// GetSnapshots retrieves all snapshots for a given node.
func (s *Service) GetSnapshots(ctx context.Context, nodeID int64, limit, offset int) ([]Snapshot, error) {
	return s.repo.GetSnapshotsByNode(ctx, GetSnapshotsByNodeParams{
		NodeID: nodeID,
		Limit:  int32(limit),
		Offset: int32(offset),
	})
}

// processEntityRecursively processes an entity and all its nested entities recursively.
func (s *Service) processEntityRecursively(ctx context.Context, entity *diodepb.Entity) (*Node, error) {
	if entity == nil || entity.GetEntity() == nil {
		return nil, nil
	}

	// Extract node type using proto names for consistency
	nodeType := getEntityTypeName(entity)
	if nodeType == "" {
		return nil, fmt.Errorf("unknown entity type")
	}

	// Generate content hash for same-request deduplication only
	fingerprinter := entityhash.NewEntityFingerprinter()
	contentHash, err := fingerprinter.GenerateEntityHash(entity)
	if err != nil {
		return nil, fmt.Errorf("generating entity hash: %w", err)
	}

	// Check cache using content hash (same-request deduplication)
	cacheKey := fmt.Sprintf("%s:%s", nodeType, contentHash)
	if cachedNode, exists := s.nodeCache[cacheKey]; exists {
		return cachedNode, nil
	}

	// An earlier entity of the same request already processed this exact
	// entity and its whole subtree, and committed them. Reuse the node; the
	// caller still links it to its parent. Keep it in nodeCache so that
	// propagation still sees its references.
	if requestNode, exists := s.requestNodes[cacheKey]; exists {
		s.nodeCache[cacheKey] = requestNode
		return requestNode, nil
	}

	// Try to find existing entity match (diode_id checked first, then other metadata, then field-based, then content hash)
	bestMatch := s.findEntityMatch(ctx, entity, nodeType, contentHash)

	// Determine externalID: use existing node's UUID or generate new one
	var externalID string
	if bestMatch != nil && bestMatch.ExternalID != nil {
		externalID = *bestMatch.ExternalID
	} else {
		externalID = uuid.New().String()
	}

	// Marshal entity data
	entityData, err := protojson.Marshal(entity)
	if err != nil {
		return nil, fmt.Errorf("marshaling entity: %w", err)
	}

	// Process node: either update matched node or create new one
	var node *Node
	if bestMatch != nil && bestMatch.NodeID != nil {
		node, err = s.updateMatchedNode(ctx, bestMatch, nodeType, entityData, entity, contentHash)
		if err != nil {
			return nil, err
		}
	} else {
		node, err = s.upsertNode(ctx, externalID, nodeType, entityData, entity, contentHash)
		if err != nil {
			return nil, fmt.Errorf("upserting node: %w", err)
		}
	}

	// Cache the node for deduplication
	s.nodeCache[cacheKey] = node

	// Recursively process all nested entities and create edges
	if err := s.createEdgesForNode(ctx, entity, node, nodeType, externalID); err != nil {
		return nil, err
	}

	return node, nil
}

// updateMatchedNode updates an existing matched node with new entity data.
func (s *Service) updateMatchedNode(ctx context.Context, bestMatch *matching.MatchResult, nodeType string, entityData json.RawMessage, entity *diodepb.Entity, contentHash string) (*Node, error) {
	if bestMatch.ExternalID == nil {
		return nil, fmt.Errorf("matched node missing external ID")
	}

	existingNode, err := s.repo.FindNode(ctx, FindNodeParams{
		NodeType:   nodeType,
		ExternalID: *bestMatch.ExternalID,
	})
	if err != nil {
		return nil, fmt.Errorf("finding existing matched node: %w", err)
	}

	// Extract matching attributes from the new entity data
	matchingData, err := s.extractMatchingAttributes(nodeType, entityData)
	if err != nil {
		s.logger.Warn("failed to extract matching attributes, using full data", "error", err, "node_type", nodeType)
		matchingData = entityData
	}

	// Extract metadata from entity and source. The snapshot keeps the merged
	// metadata; the node update gets the entity-level and request-level parts
	// apart, because only a change to the entity-level part is a node change.
	metadata, err := s.extractMetadata(entity)
	if err != nil {
		s.logger.Warn("failed to extract metadata", "error", err, "node_type", nodeType)
		metadata = json.RawMessage("{}")
	}
	entityMetadata, err := s.extractEntityMetadata(entity)
	if err != nil {
		s.logger.Warn("failed to extract entity metadata", "error", err, "node_type", nodeType)
		entityMetadata = json.RawMessage("{}")
	}
	requestMetadata, err := s.marshalRequestMetadata()
	if err != nil {
		s.logger.Warn("failed to marshal request metadata", "error", err, "node_type", nodeType)
		requestMetadata = json.RawMessage("{}")
	}

	// Ensure source_match.diode_id is set to externalID for future lookups
	metadata = s.ensureDiodeID(metadata, existingNode.ExternalID)
	entityMetadata = s.ensureDiodeID(entityMetadata, existingNode.ExternalID)

	// Write the node only when the ingestion changes it, or when its
	// last_seen_ts is due for a refresh. Count the sighting once per request.
	requestKey := fmt.Sprintf("%s:%s", nodeType, existingNode.ExternalID)
	updated, wrote, err := s.repo.UpdateNodeIfChanged(ctx, UpdateNodeIfChangedParams{
		NodeType:        nodeType,
		ExternalID:      existingNode.ExternalID,
		Data:            matchingData,
		Metadata:        entityMetadata,
		RequestMetadata: requestMetadata,
		ContentHash:     ptrIfNonEmpty(contentHash),
		CountSighting:   !s.seenInThisRequest[requestKey],
	})
	if err != nil {
		return nil, fmt.Errorf("updating matched node: %w", err)
	}
	s.seenInThisRequest[requestKey] = true

	result := existingNode
	if wrote {
		result = updated
	}

	// Create snapshot with full entity data, metadata, and content hash for dedup
	if err := s.createSnapshot(ctx, result.ID, entityData, metadata, contentHash); err != nil {
		return nil, fmt.Errorf("creating snapshot for node %d: %w", result.ID, err)
	}

	node := &Node{
		ID:             result.ID,
		ExternalID:     result.ExternalID,
		NodeType:       result.NodeType,
		Data:           result.Data,
		DuplicateCount: result.DuplicateCount,
		Metadata:       result.Metadata,
	}

	// Track the node for propagation only when its data changed. Both values
	// come back from jsonb columns, so equal data has equal bytes.
	if wrote && !bytes.Equal(existingNode.Data, updated.Data) {
		nodeKey := fmt.Sprintf("%s:%s", nodeType, result.ExternalID)
		s.updatedNodes[nodeKey] = node
	}

	s.logger.Debug("reused existing matched node",
		"matched_node_id", *bestMatch.NodeID,
		"confidence", float64(bestMatch.Confidence),
		"reason", bestMatch.MatchReason,
		"node_written", wrote,
		"duplicate_count", node.DuplicateCount,
		"external_id", result.ExternalID)

	return node, nil
}

// upsertNode creates or updates a node, incrementing duplicate count only once per ingestion request.
func (s *Service) upsertNode(ctx context.Context, externalID, nodeType string, fullEntityData json.RawMessage, entity *diodepb.Entity, contentHash string) (*Node, error) {
	// Extract matching attributes from full entity data
	matchingData, err := s.extractMatchingAttributes(nodeType, fullEntityData)
	if err != nil {
		s.logger.Warn("failed to extract matching attributes, using full data", "error", err, "node_type", nodeType)
		matchingData = fullEntityData
	}

	// Extract metadata from entity and source
	metadata, err := s.extractMetadata(entity)
	if err != nil {
		s.logger.Warn("failed to extract metadata", "error", err, "node_type", nodeType)
		metadata = json.RawMessage("{}")
	}

	// Ensure source_match.diode_id is set to externalID for future lookups
	metadata = s.ensureDiodeID(metadata, externalID)

	// Create a unique key for this node in this request
	requestKey := fmt.Sprintf("%s:%s", nodeType, externalID)

	// Check if we've already processed this node in this ingestion request
	alreadySeenInRequest := s.seenInThisRequest[requestKey]

	contentHashPtr := ptrIfNonEmpty(contentHash)

	var result Node

	if alreadySeenInRequest {
		// This node was already seen in this request - update data but don't increment duplicate count
		result, err = s.repo.UpdateNodeData(ctx, UpdateNodeDataParams{
			NodeType:    nodeType,
			ExternalID:  externalID,
			Data:        matchingData,
			Metadata:    metadata,
			ContentHash: contentHashPtr,
		})
		if err != nil {
			return nil, fmt.Errorf("updating node %s/%s: %w", nodeType, externalID, err)
		}
	} else {
		// First time seeing this node in this request - normal upsert with duplicate count increment
		result, err = s.repo.UpsertNode(ctx, UpsertNodeParams{
			ExternalID:  externalID,
			NodeType:    nodeType,
			Data:        matchingData,
			Metadata:    metadata,
			ContentHash: contentHashPtr,
		})
		if err != nil {
			return nil, fmt.Errorf("upserting node %s/%s: %w", nodeType, externalID, err)
		}
		// Mark this node as seen in this request
		s.seenInThisRequest[requestKey] = true
	}

	// Create snapshot with full entity data, metadata, and content hash for dedup
	if err := s.createSnapshot(ctx, result.ID, fullEntityData, metadata, contentHash); err != nil {
		return nil, fmt.Errorf("creating snapshot for node %d: %w", result.ID, err)
	}

	return &Node{
		ID:             result.ID,
		ExternalID:     result.ExternalID,
		NodeType:       result.NodeType,
		Data:           result.Data,
		DuplicateCount: result.DuplicateCount,
		Metadata:       result.Metadata,
	}, nil
}

// createSnapshot creates or reuses a snapshot for the given node and records ingestion metadata.
// If the entity data (identified by dataHash) hasn't changed since the last snapshot,
// the existing snapshot is reused and only a new metadata row is inserted.
func (s *Service) createSnapshot(ctx context.Context, nodeID int64, fullEntityData, metadata json.RawMessage, dataHash string) error {
	snapshotID, err := s.findOrCreateSnapshot(ctx, nodeID, fullEntityData, dataHash)
	if err != nil {
		return err
	}

	// Record ingestion metadata for this snapshot
	if isNonEmptyJSON(metadata) {
		if _, err := s.repo.InsertSnapshotMetadata(ctx, InsertSnapshotMetadataParams{
			SnapshotID: snapshotID,
			Metadata:   metadata,
		}); err != nil {
			return fmt.Errorf("inserting snapshot metadata: %w", err)
		}
	}

	// Clean up expired snapshots (0 means no pruning)
	if s.snapshotRetentionDays > 0 {
		if err := s.repo.CleanupExpiredSnapshots(ctx, CleanupExpiredSnapshotsParams{
			NodeID:        nodeID,
			RetentionDays: int32(s.snapshotRetentionDays),
		}); err != nil {
			s.logger.Warn("failed to cleanup expired snapshots", "error", err, "node_id", nodeID)
		}
	}

	return nil
}

// findOrCreateSnapshot returns the ID of an existing snapshot with the same data hash,
// or inserts a new snapshot and returns its ID.
func (s *Service) findOrCreateSnapshot(ctx context.Context, nodeID int64, fullEntityData json.RawMessage, dataHash string) (int64, error) {
	if dataHash != "" {
		existing, err := s.repo.FindLatestSnapshotByHash(ctx, FindLatestSnapshotByHashParams{
			NodeID:   nodeID,
			DataHash: dataHash,
		})
		if err == nil {
			s.logger.Debug("reusing existing snapshot (data unchanged)",
				"node_id", nodeID, "snapshot_id", existing.ID, "data_hash", dataHash)
			return existing.ID, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return 0, fmt.Errorf("checking for existing snapshot: %w", err)
		}
	}

	snapshot, err := s.repo.InsertSnapshot(ctx, InsertSnapshotParams{
		NodeID:       nodeID,
		SnapshotData: fullEntityData,
		DataHash:     dataHash,
	})
	if err != nil {
		return 0, fmt.Errorf("inserting snapshot: %w", err)
	}
	return snapshot.ID, nil
}
