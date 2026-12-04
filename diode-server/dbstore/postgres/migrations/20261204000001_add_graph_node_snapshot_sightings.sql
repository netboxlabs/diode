-- +goose Up

-- graph_node_snapshot_metadata gets one row per node sighting, so a node seen
-- again with the same metadata (for example the same run_id) adds a repeat
-- row each time. graph_node_snapshot_sightings keeps one row per
-- (snapshot, metadata) pair and records when the pair was last seen, so that
-- history can be pruned by age.
--
-- New sightings go to the new table. graph_node_snapshot_metadata is not
-- copied or changed here: copying it would take hours on a large table. It
-- stays readable through graph_node_snapshot_history until it ages out.
CREATE TABLE IF NOT EXISTS graph_node_snapshot_sightings (
    id BIGSERIAL PRIMARY KEY,
    snapshot_id BIGINT NOT NULL REFERENCES graph_node_snapshots(id) ON DELETE CASCADE,
    metadata JSONB NOT NULL,
    -- jsonb text output is canonical, so equal metadata gives an equal hash.
    metadata_hash UUID NOT NULL GENERATED ALWAYS AS (md5(metadata::text)::uuid) STORED,
    first_seen_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    last_seen_at TIMESTAMP WITH TIME ZONE NOT NULL DEFAULT NOW(),
    CONSTRAINT graph_node_snapshot_sightings_snapshot_metadata_key UNIQUE (snapshot_id, metadata_hash)
);

-- Metadata filters use only @>, which jsonb_path_ops serves with a smaller index.
CREATE INDEX IF NOT EXISTS idx_graph_node_snapshot_sightings_metadata
    ON graph_node_snapshot_sightings USING GIN (metadata jsonb_path_ops);
-- For pruning by age.
CREATE INDEX IF NOT EXISTS idx_graph_node_snapshot_sightings_last_seen_at
    ON graph_node_snapshot_sightings (last_seen_at);

-- All snapshot history: new sightings and the rows of the old table.
CREATE OR REPLACE VIEW graph_node_snapshot_history AS
SELECT snapshot_id, metadata FROM graph_node_snapshot_sightings
UNION ALL
SELECT snapshot_id, metadata FROM graph_node_snapshot_metadata;

-- +goose Down

DROP VIEW IF EXISTS graph_node_snapshot_history;
DROP TABLE IF EXISTS graph_node_snapshot_sightings;
