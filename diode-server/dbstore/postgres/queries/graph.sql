-- name: UpsertGraphNode :one
INSERT INTO graph_nodes (external_id, node_type, data, duplicate_count, last_seen_ts, metadata, content_hash)
VALUES ($1, $2, $3, 1, NOW(), $4, $5)
ON CONFLICT (node_type, external_id)
DO UPDATE SET
    data = EXCLUDED.data,
    duplicate_count = graph_nodes.duplicate_count + 1,
    last_seen_ts = NOW(),
    updated_at = NOW(),
    metadata = graph_nodes.metadata || EXCLUDED.metadata,
    content_hash = COALESCE(EXCLUDED.content_hash, graph_nodes.content_hash)
RETURNING id, external_id, node_type, data, duplicate_count, created_at, updated_at, last_seen_ts, metadata, content_hash;

-- name: UpdateGraphNodeData :one
UPDATE graph_nodes
SET data = $3, last_seen_ts = NOW(), updated_at = NOW(), metadata = graph_nodes.metadata || $4, content_hash = COALESCE($5, graph_nodes.content_hash)
WHERE node_type = $1 AND external_id = $2
RETURNING id, external_id, node_type, data, duplicate_count, created_at, updated_at, last_seen_ts, metadata, content_hash;

-- name: UpdateGraphNodeIfChanged :one
-- Updates an existing node only when the write changes its content, the
-- source_match entry of its metadata, or when last_seen_ts is more than one
-- hour old. Otherwise it returns no row, so an unchanged node is not rewritten
-- and not locked.
-- With a content hash, the hash decides if the content changed: like the hash,
-- the node data can hold the entity's metadata, and only its source_match
-- entry is content. Without a hash (a reference refresh), the data decides.
-- Node lookups by metadata use only source_match. Other metadata, of the
-- request or of the entity (for example run_id or job_id), can change on every
-- ingestion run, so it is not a change by itself: it is written with a real
-- change or with the hourly refresh. Entity-level metadata wins over
-- request_metadata.
-- The update_graph_nodes_updated_at trigger sets updated_at on every write.
UPDATE graph_nodes
SET data = sqlc.arg('data')::jsonb,
    metadata = graph_nodes.metadata || sqlc.arg('request_metadata')::jsonb || sqlc.arg('metadata')::jsonb,
    content_hash = COALESCE(sqlc.narg('content_hash')::text, graph_nodes.content_hash),
    duplicate_count = graph_nodes.duplicate_count + CASE WHEN sqlc.arg('count_sighting')::bool THEN 1 ELSE 0 END,
    last_seen_ts = NOW()
WHERE graph_nodes.node_type = sqlc.arg('node_type')
  AND graph_nodes.external_id = sqlc.arg('external_id')
  AND (
    (sqlc.narg('content_hash')::text IS NULL AND graph_nodes.data IS DISTINCT FROM sqlc.arg('data')::jsonb)
    OR graph_nodes.metadata -> 'source_match' IS DISTINCT FROM (graph_nodes.metadata || sqlc.arg('metadata')::jsonb) -> 'source_match'
    OR graph_nodes.content_hash IS DISTINCT FROM COALESCE(sqlc.narg('content_hash')::text, graph_nodes.content_hash)
    OR graph_nodes.last_seen_ts IS NULL
    OR graph_nodes.last_seen_ts < NOW() - INTERVAL '1 hour'
  )
RETURNING id, external_id, node_type, data, duplicate_count, created_at, updated_at, last_seen_ts, metadata, content_hash;

-- name: FindGraphNode :one
SELECT id, external_id, node_type, data, duplicate_count, created_at, updated_at, last_seen_ts, metadata, content_hash
FROM graph_nodes
WHERE node_type = $1 AND external_id = $2;

-- name: FindNodeByContentHash :one
-- Finds a single node by content hash for fallback matching when entity matcher config is missing.
SELECT id, external_id, node_type, data, duplicate_count, created_at, updated_at, last_seen_ts, metadata, content_hash
FROM graph_nodes
WHERE node_type = $1 AND content_hash = $2
LIMIT 1;

-- name: UpsertGraphEdge :exec
INSERT INTO graph_edges (source_node_id, target_node_id, edge_type, properties)
VALUES ($1, $2, $3, $4)
ON CONFLICT (source_node_id, target_node_id, edge_type)
DO UPDATE SET properties = EXCLUDED.properties
-- Skip the write when the edge already holds these properties.
WHERE graph_edges.properties IS DISTINCT FROM EXCLUDED.properties;

-- name: UpsertGraphEdgeWithConfidence :exec
INSERT INTO graph_edges (source_node_id, target_node_id, edge_type, properties, confidence_score, match_reason, matching_fields, edge_subtype)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (source_node_id, target_node_id, edge_type)
DO UPDATE SET
    properties = EXCLUDED.properties,
    confidence_score = EXCLUDED.confidence_score,
    match_reason = EXCLUDED.match_reason,
    matching_fields = EXCLUDED.matching_fields,
    edge_subtype = EXCLUDED.edge_subtype;

-- name: GetGraphNodesByType :many
SELECT id, external_id, node_type, data, duplicate_count, created_at, updated_at, last_seen_ts, metadata, content_hash
FROM graph_nodes
WHERE node_type = $1
ORDER BY updated_at DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: GetConnectedNodes :many
SELECT
    target.id,
    target.external_id,
    target.node_type,
    target.data,
    target.duplicate_count,
    target.last_seen_ts,
    target.metadata,
    target.content_hash,
    edges.edge_type,
    edges.properties as edge_properties
FROM graph_edges edges
JOIN graph_nodes target ON edges.target_node_id = target.id
WHERE edges.source_node_id = $1;

-- name: GetNodesByFrequency :many
SELECT id, external_id, node_type, data, duplicate_count, created_at, updated_at, last_seen_ts, metadata, content_hash
FROM graph_nodes
WHERE duplicate_count >= $1
ORDER BY duplicate_count DESC, updated_at DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: SearchGraphNodes :many
-- search_term is REQUIRED (non-null, non-empty string) to prevent full table scans.
-- Empty string returns no results. Use GetGraphNodesByType for listing without filter.
-- node_type is optional - pass NULL to search across all types.
-- Note: Very long search_term values may cause slow scans on large datasets.
SELECT id, external_id, node_type, data, duplicate_count, created_at, updated_at, last_seen_ts, metadata, content_hash
FROM graph_nodes
WHERE (node_type = sqlc.narg('node_type')::text OR sqlc.narg('node_type')::text IS NULL)
  AND LENGTH(sqlc.arg('search_term')::text) > 0
  AND (
    external_id ILIKE '%' || sqlc.arg('search_term')::text || '%'
    OR data::text ILIKE '%' || sqlc.arg('search_term')::text || '%'
  )
ORDER BY duplicate_count DESC, updated_at DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: GetGraphStats :one
SELECT
    COUNT(*) as total_nodes,
    COUNT(DISTINCT node_type) as unique_node_types,
    SUM(duplicate_count) as total_observations,
    AVG(duplicate_count) as avg_observations_per_node
FROM graph_nodes;

-- name: GetGraphStatsByType :many
SELECT
    node_type,
    COUNT(*) as node_count,
    SUM(duplicate_count) as total_observations,
    AVG(duplicate_count) as avg_observations_per_node,
    MAX(duplicate_count) as max_observations,
    MIN(created_at) as first_seen,
    MAX(updated_at) as last_seen
FROM graph_nodes
GROUP BY node_type
ORDER BY node_count DESC;

-- Entity matching queries for confidence-based matching

-- name: FindNodesByFieldMatch :many
SELECT id, external_id, node_type, data, duplicate_count, created_at, updated_at, last_seen_ts, metadata, content_hash
FROM graph_nodes
WHERE node_type = $1
  AND (
    -- Support matching by single JSON field (only if json_field is provided)
    (sqlc.narg('json_field')::text IS NOT NULL AND data->>sqlc.narg('json_field')::text = sqlc.narg('field_value')::text)
    -- Support matching by nested JSON path (only if nested_path is provided)
    OR (sqlc.narg('nested_path')::text[] IS NOT NULL AND data#>>sqlc.narg('nested_path')::text[] = sqlc.narg('nested_value')::text)
  )
ORDER BY duplicate_count DESC, updated_at DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: FindNodesByMultiFieldMatch :many
SELECT id, external_id, node_type, data, duplicate_count, created_at, updated_at, last_seen_ts, metadata, content_hash
FROM graph_nodes
WHERE node_type = $1
  AND (
    -- Primary field match (required)
    data->>sqlc.arg('primary_field')::text = sqlc.arg('primary_value')::text
    -- Secondary field match (optional)
    AND (sqlc.narg('secondary_field')::text IS NULL
         OR data->>sqlc.narg('secondary_field')::text = sqlc.narg('secondary_value')::text)
    -- Tertiary field match (optional)
    AND (sqlc.narg('tertiary_field')::text IS NULL
         OR data->>sqlc.narg('tertiary_field')::text = sqlc.narg('tertiary_value')::text)
  )
ORDER BY duplicate_count DESC, updated_at DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: FindNodesByExactFieldMatch :many
-- Uses GIN index (idx_graph_nodes_data_gin) for fast exact field matching.
-- Callers pass match_filter as JSONB, e.g., '{"name": "exact_value"}' or '{"name": "x", "serial": "y"}'.
-- Fuzzy/pattern matching should be done in the application layer (matching package).
SELECT id, external_id, node_type, data, duplicate_count, created_at, updated_at, last_seen_ts, metadata, content_hash
FROM graph_nodes
WHERE node_type = $1
  AND data @> sqlc.arg('match_filter')::jsonb
ORDER BY duplicate_count DESC, updated_at DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: FindNodesByComplexMatch :many
SELECT id, external_id, node_type, data, duplicate_count, created_at, updated_at, last_seen_ts, metadata, content_hash
FROM graph_nodes
WHERE node_type = $1
  AND (
    -- Support JSONB containment queries
    (sqlc.narg('contains_filter')::jsonb IS NULL OR data @> sqlc.narg('contains_filter')::jsonb)
    -- Support JSONB path existence
    AND (sqlc.narg('path_exists')::text IS NULL OR data ? sqlc.narg('path_exists')::text)
    -- Support regex matching on text fields
    AND (sqlc.narg('regex_field')::text IS NULL OR sqlc.narg('regex_pattern')::text IS NULL
         OR data->>sqlc.narg('regex_field')::text ~ sqlc.narg('regex_pattern')::text)
  )
ORDER BY duplicate_count DESC, updated_at DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- Snapshot management queries

-- name: InsertSnapshot :one
-- Atomically inserts a snapshot with next sequence number using advisory lock to prevent races.
-- Uses namespaced lock (1=snapshot_insert, node_id) to avoid clashes with other advisory locks.
-- data_hash is a SHA256 of the entity data (excluding metadata) for deduplication.
WITH lock AS (
    SELECT pg_advisory_xact_lock(1, $1::int)
)
INSERT INTO graph_node_snapshots (node_id, snapshot_data, sequence_number, data_hash)
SELECT $1, $2, COALESCE(MAX(sequence_number), 0) + 1, $3
FROM graph_node_snapshots, lock
WHERE node_id = $1
RETURNING id, node_id, snapshot_data, sequence_number, created_at, data_hash;

-- name: FindLatestSnapshotByHash :one
-- Finds the latest snapshot for a node with a matching data_hash.
-- Used for deduplication: if entity data hasn't changed, reuse existing snapshot.
SELECT id, node_id, snapshot_data, sequence_number, created_at, data_hash
FROM graph_node_snapshots
WHERE node_id = $1 AND data_hash = $2
ORDER BY sequence_number DESC
LIMIT 1;

-- name: RecordSnapshotMetadata :exec
-- Records that an ingestion saw a snapshot with this metadata. There is one
-- row per (snapshot, metadata) pair. A repeat sighting writes nothing and,
-- unlike DO UPDATE, locks no row, so transactions that share nested nodes do
-- not deadlock on it.
INSERT INTO graph_node_snapshot_sightings (snapshot_id, metadata)
VALUES ($1, $2)
ON CONFLICT (snapshot_id, metadata_hash) DO NOTHING;

-- name: GetLatestSnapshot :one
SELECT id, node_id, snapshot_data, sequence_number, created_at, data_hash
FROM graph_node_snapshots
WHERE node_id = $1
ORDER BY sequence_number DESC
LIMIT 1;

-- name: GetSnapshotsByNode :many
SELECT id, node_id, snapshot_data, sequence_number, created_at, data_hash
FROM graph_node_snapshots
WHERE node_id = $1
ORDER BY sequence_number DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: TryLockSnapshotHistoryPrune :one
-- Takes the transaction-scoped lock that lets one process at a time prune
-- snapshot history. Namespace 2 keeps it apart from the snapshot insert lock (1).
SELECT pg_try_advisory_xact_lock(2, 0);

-- name: DeleteExpiredSnapshotSightings :execrows
-- Deletes one batch of snapshot sightings created before older_than.
DELETE FROM graph_node_snapshot_sightings
WHERE id IN (
    SELECT s.id
    FROM graph_node_snapshot_sightings s
    WHERE s.created_at < sqlc.arg('older_than')::timestamptz
    LIMIT sqlc.arg('batch_size')::int
);

-- name: GetNewestSnapshotMetadataCreatedAt :one
-- Returns when the newest row of the old graph_node_snapshot_metadata table
-- was created. No row means the table is empty.
SELECT created_at FROM graph_node_snapshot_metadata ORDER BY id DESC LIMIT 1;

-- name: SetLocalLockTimeout :exec
-- Sets lock_timeout for the rest of the current transaction.
SELECT set_config('lock_timeout', sqlc.arg('timeout')::text, true);

-- name: TruncateSnapshotMetadata :exec
-- Empties the old graph_node_snapshot_metadata table at once.
TRUNCATE graph_node_snapshot_metadata;

-- name: GetNodeWithLatestSnapshot :one
-- Note: snapshot fields use COALESCE defaults for NULL safety when no snapshot exists
-- sequence_number = 0 and empty snapshot_data indicate no snapshot
SELECT
    n.id, n.external_id, n.node_type, n.data as matching_data, n.duplicate_count, n.last_seen_ts, n.created_at, n.updated_at, n.metadata,
    COALESCE(s.snapshot_data, '{}'::jsonb) as snapshot_data,
    COALESCE(s.sequence_number, 0) as sequence_number,
    s.created_at as snapshot_created_at
FROM graph_nodes n
LEFT JOIN LATERAL (
    SELECT snapshot_data, sequence_number, created_at
    FROM graph_node_snapshots
    WHERE node_id = n.id
    ORDER BY sequence_number DESC
    LIMIT 1
) s ON true
WHERE n.node_type = $1 AND n.external_id = $2;

-- name: ListNodes :many
-- Returns nodes with their latest snapshot. No metadata filtering.
SELECT
    n.id, n.external_id, n.node_type,
    n.data AS matching_data, n.duplicate_count,
    n.last_seen_ts, n.created_at, n.updated_at, n.metadata,
    COALESCE(s.snapshot_data, '{}'::jsonb) AS snapshot_data,
    COALESCE(s.sequence_number, 0) AS sequence_number,
    s.created_at AS snapshot_created_at
FROM graph_nodes n
LEFT JOIN LATERAL (
    SELECT snapshot_data, sequence_number, created_at
    FROM graph_node_snapshots
    WHERE node_id = n.id
    ORDER BY sequence_number DESC
    LIMIT 1
) s ON true
WHERE
    (n.node_type = ANY(sqlc.narg('node_types')::text[]) OR sqlc.narg('node_types')::text[] IS NULL)
ORDER BY n.updated_at DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: ListNodesBySnapshotMetadata :many
-- Finds nodes whose snapshots have matching metadata (e.g., run_id).
-- Starts from the snapshot history to use its GIN indexes, then joins outward.
-- Returns the entity state (snapshot) that was active at the time of the matching ingestion.
-- Uses a subquery to first identify matching nodes, then fetches full data with consistent ordering.
SELECT
    n.id, n.external_id, n.node_type,
    n.data AS matching_data, n.duplicate_count,
    n.last_seen_ts, n.created_at, n.updated_at, n.metadata,
    snap.snapshot_data,
    snap.sequence_number,
    snap.created_at AS snapshot_created_at,
    sm.metadata AS snapshot_metadata
FROM graph_nodes n
JOIN LATERAL (
    SELECT m.snapshot_id, m.metadata
    FROM graph_node_snapshot_history m
    JOIN graph_node_snapshots s ON s.id = m.snapshot_id
    WHERE s.node_id = n.id
      AND m.metadata @> sqlc.arg('metadata_filter')::jsonb
    ORDER BY s.sequence_number DESC
    LIMIT 1
) sm ON true
JOIN graph_node_snapshots snap ON snap.id = sm.snapshot_id
WHERE
    n.id IN (
        SELECT DISTINCT s2.node_id
        FROM graph_node_snapshot_history m2
        JOIN graph_node_snapshots s2 ON s2.id = m2.snapshot_id
        WHERE m2.metadata @> sqlc.arg('metadata_filter')::jsonb
    )
    AND (n.node_type = ANY(sqlc.narg('node_types')::text[]) OR sqlc.narg('node_types')::text[] IS NULL)
ORDER BY n.updated_at DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- Metadata-based lookup queries

-- name: FindNodeByMetadata :one
-- Finds a single node by exact metadata key-value match using GIN index.
-- Uses @> containment operator for efficient indexed lookup.
SELECT id, external_id, node_type, data, duplicate_count, created_at, updated_at, last_seen_ts, metadata, content_hash
FROM graph_nodes
WHERE node_type = $1
  AND metadata @> sqlc.arg('metadata_filter')::jsonb
LIMIT 1;

-- name: FindNodesByMetadata :many
-- Finds all nodes matching metadata filter using GIN index.
-- node_type is optional - pass NULL to search across all types.
SELECT id, external_id, node_type, data, duplicate_count, created_at, updated_at, last_seen_ts, metadata, content_hash
FROM graph_nodes
WHERE (node_type = sqlc.narg('node_type')::text OR sqlc.narg('node_type')::text IS NULL)
  AND metadata @> sqlc.arg('metadata_filter')::jsonb
ORDER BY duplicate_count DESC, updated_at DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: UpdateGraphNodeMetadata :one
-- Updates only the metadata field, merging with existing metadata.
UPDATE graph_nodes
SET metadata = graph_nodes.metadata || $3, updated_at = NOW()
WHERE node_type = $1 AND external_id = $2
RETURNING id, external_id, node_type, data, duplicate_count, created_at, updated_at, last_seen_ts, metadata, content_hash;
