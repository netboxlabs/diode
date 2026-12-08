-- +goose NO TRANSACTION
-- +goose Up

-- ingestion_logs_stats holds the columns of an ingestion log that change
-- after insert, one narrow row per log. Re-ingesting an unchanged entity
-- updates its log up to three times (duplicate bookkeeping and requeue,
-- claim, final state); each UPDATE writes a new version of the whole row,
-- entity JSON included, plus an entry in every index, because the
-- updated_at trigger makes no update HOT. With the changing columns in
-- their own table, ingestion_logs becomes insert-only and each update
-- writes a ~90-byte row and the index entries of the narrow table instead.
--
-- object_type and ingestion_ts are copies, written once at insert, so the
-- (state, object_type) counters and the (state, ingestion_ts) index stay on
-- one table. Nothing updates them on ingestion_logs.
--
-- This migration creates and fills the table without blocking writers. It
-- runs outside a transaction and commits every batch. The next migration
-- takes the lock and switches over; the one after it validates the foreign
-- key.
--
-- Writers keep changing ingestion_logs while the backfill runs. A row
-- trigger records the id of every row they insert, update or delete in
-- ingestion_logs_stats_dirty, and ingestion_logs_stats_catch_up() copies
-- those rows again. The switch-over then has only the rows written since the
-- last catch-up to copy under its lock, however large the table is.
--
-- The table has no foreign key yet: checking one would lock every
-- ingestion_logs row the backfill copies. The switch-over adds it.

-- Large tenants set a default statement_timeout. goose runs a NO TRANSACTION
-- migration on one connection, so this holds until the RESET at the end.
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

CREATE TABLE IF NOT EXISTS ingestion_logs_stats_dirty (ingestion_log_id INTEGER NOT NULL);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ingestion_logs_stats_mark_dirty()
RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        INSERT INTO ingestion_logs_stats_dirty VALUES (OLD.id);
    ELSE
        INSERT INTO ingestion_logs_stats_dirty VALUES (NEW.id);
    END IF;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

-- CREATE TRIGGER waits for the writers that are in flight, so every write
-- the backfill below cannot see is recorded. A rerun keeps the trigger it
-- finds: dropping it would lose the writes in between.
-- +goose StatementBegin
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_trigger
                   WHERE tgname = 'ingestion_logs_stats_mark_dirty' AND tgrelid = 'ingestion_logs'::regclass) THEN
        CREATE TRIGGER ingestion_logs_stats_mark_dirty
            AFTER INSERT OR UPDATE OR DELETE ON ingestion_logs
            FOR EACH ROW
            EXECUTE FUNCTION ingestion_logs_stats_mark_dirty();
    END IF;
END
$$;
-- +goose StatementEnd

-- Takes the recorded ids and brings their stats rows in line with
-- ingestion_logs: a row that is gone loses its stats row, any other row is
-- copied again. One statement, so the ids and the rows are read from one
-- snapshot; an id a concurrent writer records later stays for the next call.
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ingestion_logs_stats_catch_up()
RETURNS VOID AS $$
    WITH taken AS (
        DELETE FROM ingestion_logs_stats_dirty RETURNING ingestion_log_id
    ), ids AS (
        SELECT DISTINCT ingestion_log_id AS id FROM taken
    ), gone AS (
        DELETE FROM ingestion_logs_stats s
        USING ids
        WHERE s.ingestion_log_id = ids.id
          AND NOT EXISTS (SELECT 1 FROM ingestion_logs il WHERE il.id = ids.id)
    )
    INSERT INTO ingestion_logs_stats (ingestion_log_id, state, error, requeued_from_state, duplicate_count,
                                      last_seen, updated_at, object_type, ingestion_ts)
    SELECT il.id, il.state, il.error, il.requeued_from_state, il.duplicate_count, il.last_seen, il.updated_at,
           il.object_type, il.ingestion_ts
    FROM ingestion_logs il
    JOIN ids ON ids.id = il.id
    ON CONFLICT (ingestion_log_id) DO UPDATE
    SET state               = EXCLUDED.state,
        error               = EXCLUDED.error,
        requeued_from_state = EXCLUDED.requeued_from_state,
        duplicate_count     = EXCLUDED.duplicate_count,
        last_seen           = EXCLUDED.last_seen,
        updated_at          = EXCLUDED.updated_at,
        object_type         = EXCLUDED.object_type,
        ingestion_ts        = EXCLUDED.ingestion_ts;
$$ LANGUAGE sql;
-- +goose StatementEnd

-- A rerun starts from the first id again and skips the rows it already
-- copied.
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

-- The indexes that involve state or updated_at, built on the narrow table
-- after the bulk load and outside the switch-over lock. They mirror the ones
-- the cutover migration drops from ingestion_logs, except the index on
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

-- Column statistics and the visibility map for the first queries after the
-- switch-over.
VACUUM (ANALYZE) ingestion_logs_stats;

-- The writes recorded so far, copied before the lock rather than under it.
SELECT ingestion_logs_stats_catch_up();

RESET statement_timeout;

-- +goose Down

DROP TRIGGER IF EXISTS ingestion_logs_stats_mark_dirty ON ingestion_logs;
DROP FUNCTION IF EXISTS ingestion_logs_stats_mark_dirty();
DROP FUNCTION IF EXISTS ingestion_logs_stats_catch_up();
DROP TABLE IF EXISTS ingestion_logs_stats_dirty;
DROP TABLE IF EXISTS ingestion_logs_stats;
