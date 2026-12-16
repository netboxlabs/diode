-- +goose NO TRANSACTION
-- +goose Up

-- ingestion_logs_stats holds the columns of an ingestion log that change
-- after insert, one narrow row per log, so updating them rewrites neither the
-- wide ingestion_logs row nor its indexes. object_type and ingestion_ts are
-- copies, set once at insert, so the (state, object_type) counters and the
-- (state, ingestion_ts) index read one table.
--
-- Pods of the previous release use those columns on ingestion_logs until a
-- rolling upgrade replaces them, so the columns stay there, and triggers keep
-- both tables in step until the next release drops them.
--
-- The change takes three migrations, so that no step holds a lock longer than
-- it must:
--   * this one fills the table in batches it commits one by one, so it runs
--     outside a transaction and blocks no writer;
--   * 20261214000002 switches the counters to the table and adds the copy
--     back to ingestion_logs, as one transaction under a short lock;
--   * 20261214000003 validates the foreign key, a scan of both tables, after
--     that lock is released.
--
-- The table has no foreign key yet: checking one would lock every
-- ingestion_logs row the backfill copies.

-- A database can set a default statement_timeout, and on a large tenant the
-- backfill outlasts it, which would abort this migration part-way. goose runs
-- a NO TRANSACTION migration on one connection, so lifting the timeout here
-- holds until the RESET at the end.
SET statement_timeout = 0;

-- +goose StatementBegin
CREATE TABLE IF NOT EXISTS ingestion_logs_stats
(
    ingestion_log_id    INTEGER PRIMARY KEY,
    state               INTEGER,
    error               JSONB,
    requeued_from_state INTEGER,
    duplicate_count     INTEGER                  DEFAULT 0 NOT NULL,
    last_seen           TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP,
    updated_at          TIMESTAMP WITH TIME ZONE DEFAULT CURRENT_TIMESTAMP,
    object_type         VARCHAR(255),
    ingestion_ts        BIGINT
);
-- +goose StatementEnd

-- The indexes for the state and updated_at queries, built while the table is
-- empty: once the copy triggers below write it, building one would hold up
-- every writer of ingestion_logs until it is done. There is no index on
-- updated_at alone: the (updated_at, id) index serves the same scans, and
-- every index here is written on every update.
--
-- The index on ingestion_ts lets a count with a time range and no state
-- filter read this table alone, as the (state, ingestion_ts) index does for
-- one with a state filter. Through v_ingestion_logs such a count joins both
-- tables row by row.
CREATE INDEX IF NOT EXISTS idx_ingestion_logs_stats_state_id ON ingestion_logs_stats (state, ingestion_log_id);
CREATE INDEX IF NOT EXISTS idx_ingestion_logs_stats_claim_open ON ingestion_logs_stats (ingestion_log_id) WHERE state = 1;
CREATE INDEX IF NOT EXISTS idx_ingestion_logs_stats_applying ON ingestion_logs_stats (ingestion_log_id) WHERE state = 8;
CREATE INDEX IF NOT EXISTS idx_ingestion_logs_stats_state_ingestion_ts ON ingestion_logs_stats (state, ingestion_ts);
CREATE INDEX IF NOT EXISTS idx_ingestion_logs_stats_ingestion_ts ON ingestion_logs_stats (ingestion_ts);
CREATE INDEX IF NOT EXISTS idx_ingestion_logs_stats_state_updated_at ON ingestion_logs_stats (state, updated_at);
CREATE INDEX IF NOT EXISTS idx_ingestion_logs_stats_updated_at_id_desc ON ingestion_logs_stats (updated_at DESC, ingestion_log_id DESC);

-- Copies a write made to ingestion_logs to its stats row. The upsert takes
-- the row as the writer left it, so it is right whichever of it and the
-- backfill below gets to the stats row first.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ingestion_logs_stats_copy_from_log()
RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        DELETE FROM ingestion_logs_stats WHERE ingestion_log_id = OLD.id;
        RETURN NULL;
    END IF;
    INSERT INTO ingestion_logs_stats (ingestion_log_id, state, error, requeued_from_state, duplicate_count,
                                      last_seen, updated_at, object_type, ingestion_ts)
    VALUES (NEW.id, NEW.state, NEW.error, NEW.requeued_from_state, NEW.duplicate_count,
            NEW.last_seen, NEW.updated_at, NEW.object_type, NEW.ingestion_ts)
    ON CONFLICT (ingestion_log_id) DO UPDATE
    SET state               = EXCLUDED.state,
        error               = EXCLUDED.error,
        requeued_from_state = EXCLUDED.requeued_from_state,
        duplicate_count     = EXCLUDED.duplicate_count,
        last_seen           = EXCLUDED.last_seen,
        updated_at          = EXCLUDED.updated_at,
        object_type         = EXCLUDED.object_type,
        ingestion_ts        = EXCLUDED.ingestion_ts;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

-- Code that writes the old columns always inserts a state. The current code
-- inserts none on ingestion_logs and writes its own stats row. An update made
-- by a trigger (the copy back from ingestion_logs_stats) is not copied again.
--
-- CREATE TRIGGER waits for the writers that are in flight, so the backfill
-- below sees every row no trigger copies. A rerun keeps the triggers it
-- finds.
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_trigger
                   WHERE tgname = 'ingestion_logs_stats_copy_insert' AND tgrelid = 'ingestion_logs'::regclass) THEN
        CREATE TRIGGER ingestion_logs_stats_copy_insert
            AFTER INSERT ON ingestion_logs
            FOR EACH ROW
            WHEN (NEW.state IS NOT NULL)
            EXECUTE FUNCTION ingestion_logs_stats_copy_from_log();
        CREATE TRIGGER ingestion_logs_stats_copy_update
            AFTER UPDATE ON ingestion_logs
            FOR EACH ROW
            WHEN (pg_trigger_depth() = 0)
            EXECUTE FUNCTION ingestion_logs_stats_copy_from_log();
        CREATE TRIGGER ingestion_logs_stats_copy_delete
            AFTER DELETE ON ingestion_logs
            FOR EACH ROW
            EXECUTE FUNCTION ingestion_logs_stats_copy_from_log();
    END IF;
END
$$;
-- +goose StatementEnd

-- A row the triggers copied first is left as it is. A rerun starts from the
-- first id again and skips the rows it already copied.
-- +goose StatementBegin
DO $$
DECLARE
    batch_size CONSTANT BIGINT := 10000;
    last_id BIGINT;
    max_id BIGINT;
BEGIN
    SELECT coalesce(min(id), 1) - 1, coalesce(max(id), 0) INTO last_id, max_id FROM ingestion_logs;
    WHILE last_id < max_id LOOP
        INSERT INTO ingestion_logs_stats (ingestion_log_id, state, error, requeued_from_state, duplicate_count,
                                          last_seen, updated_at, object_type, ingestion_ts)
        SELECT id, state, error, requeued_from_state, duplicate_count, last_seen, updated_at, object_type, ingestion_ts
        FROM ingestion_logs
        WHERE id > last_id AND id <= last_id + batch_size
        ON CONFLICT (ingestion_log_id) DO NOTHING;
        last_id := last_id + batch_size;
        COMMIT;
    END LOOP;
END
$$;
-- +goose StatementEnd

-- Column statistics and the visibility map for the queries that read the
-- table.
VACUUM (ANALYZE) ingestion_logs_stats;

RESET statement_timeout;

-- +goose Down

DROP TRIGGER IF EXISTS ingestion_logs_stats_copy_insert ON ingestion_logs;
DROP TRIGGER IF EXISTS ingestion_logs_stats_copy_update ON ingestion_logs;
DROP TRIGGER IF EXISTS ingestion_logs_stats_copy_delete ON ingestion_logs;
DROP FUNCTION IF EXISTS ingestion_logs_stats_copy_from_log();
DROP TABLE IF EXISTS ingestion_logs_stats;
