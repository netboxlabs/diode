-- +goose Up

-- Switches ingestion logs over to ingestion_logs_stats (created, filled and
-- kept current by the previous migration): this release writes the changing
-- columns there and reads them through v_ingestion_logs. The columns stay on
-- ingestion_logs for the pods of the previous release; a trigger copies every
-- write of this release back to them. The counter and updated_at triggers
-- move to the stats table, which both releases' writes now reach.
--
-- A pod of each release writing the same log at once can deadlock: one
-- holds the ingestion_logs row and waits for the stats row, the other the
-- other way round. Postgres aborts one of them, which fails that one
-- request; claims and state updates are retried by the pollers. That lasts
-- only as long as the rollout.

-- +goose StatementBegin
-- Large tenants set a default statement_timeout, which counts the wait for
-- the lock below. Lift it for this migration's transaction only (SET LOCAL
-- reverts on commit or rollback).
SET LOCAL statement_timeout = '30min';
-- +goose StatementEnd

-- ingestion_logs first, then ingestion_logs_stats: the order the copy
-- triggers of the previous release's writes take them. Nothing below reads
-- either table.
LOCK TABLE ingestion_logs IN ACCESS EXCLUSIVE MODE;
LOCK TABLE ingestion_logs_stats IN ACCESS EXCLUSIVE MODE;

-- NOT VALID skips the scan of both tables here. New rows are checked and
-- deletes cascade from now on; the next migration validates the rows that
-- exist, without this lock.
ALTER TABLE ingestion_logs_stats
    ADD CONSTRAINT ingestion_logs_stats_ingestion_log_id_fkey
        FOREIGN KEY (ingestion_log_id) REFERENCES ingestion_logs (id) ON DELETE CASCADE NOT VALID;

-- Copies a write of this release from its stats row back to ingestion_logs.
-- The updated_at trigger of ingestion_logs sets updated_at, to the same
-- transaction time as the stats row's. A write the copy from ingestion_logs
-- made (pg_trigger_depth() > 0) is not copied back.
-- +goose StatementBegin
CREATE FUNCTION ingestion_logs_copy_from_stats()
RETURNS TRIGGER AS $$
BEGIN
    UPDATE ingestion_logs
    SET state               = NEW.state,
        error               = NEW.error,
        requeued_from_state = NEW.requeued_from_state,
        duplicate_count     = NEW.duplicate_count,
        last_seen           = NEW.last_seen
    WHERE id = NEW.ingestion_log_id;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER ingestion_logs_copy_from_stats
    AFTER INSERT OR UPDATE ON ingestion_logs_stats
    FOR EACH ROW
    WHEN (pg_trigger_depth() = 0)
    EXECUTE FUNCTION ingestion_logs_copy_from_stats();
-- +goose StatementEnd

-- The counter triggers move to the stats table. The counter functions read
-- only state and object_type from their transition tables, which both
-- tables carry, so they are reused as they are. The counters stay right
-- across the move: both tables hold the same rows here.
DROP TRIGGER IF EXISTS ingestion_log_state_object_type_counts_after_insert ON ingestion_logs;
DROP TRIGGER IF EXISTS ingestion_log_state_object_type_counts_after_update ON ingestion_logs;
DROP TRIGGER IF EXISTS ingestion_log_state_object_type_counts_after_delete ON ingestion_logs;

-- +goose StatementBegin
CREATE TRIGGER update_ingestion_logs_stats_updated_at
    BEFORE UPDATE ON ingestion_logs_stats
    FOR EACH ROW
    EXECUTE FUNCTION update_updated_at_column();
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER ingestion_log_state_object_type_counts_after_insert
AFTER INSERT ON ingestion_logs_stats
REFERENCING NEW TABLE AS new_rows
FOR EACH STATEMENT
EXECUTE FUNCTION ingestion_log_state_object_type_counts_on_insert();
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER ingestion_log_state_object_type_counts_after_update
AFTER UPDATE ON ingestion_logs_stats
REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
FOR EACH STATEMENT
EXECUTE FUNCTION ingestion_log_state_object_type_counts_on_update();
-- +goose StatementEnd

-- Deleting an ingestion log deletes its stats row, which fires this.
-- +goose StatementBegin
CREATE TRIGGER ingestion_log_state_object_type_counts_after_delete
AFTER DELETE ON ingestion_logs_stats
REFERENCING OLD TABLE AS old_rows
FOR EACH STATEMENT
EXECUTE FUNCTION ingestion_log_state_object_type_counts_on_delete();
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION rebuild_ingestion_log_state_object_type_counts()
RETURNS VOID AS $$
BEGIN
    LOCK TABLE ingestion_log_state_object_type_counts IN EXCLUSIVE MODE;
    DELETE FROM ingestion_log_state_object_type_counts;
    INSERT INTO ingestion_log_state_object_type_counts (state, object_type, n)
    SELECT state, COALESCE(object_type, ''), COUNT(*)
    FROM ingestion_logs_stats
    WHERE state IS NOT NULL
    GROUP BY state, COALESCE(object_type, '');
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

-- The ingestion log row shape this release reads, column for column, with
-- the changing columns from the stats table.
CREATE VIEW v_ingestion_logs AS
SELECT il.id,
       il.external_id,
       il.object_type,
       s.state,
       il.request_id,
       il.ingestion_ts,
       il.source_ts,
       il.producer_app_name,
       il.producer_app_version,
       il.sdk_name,
       il.sdk_version,
       il.entity,
       s.error,
       il.source_metadata,
       il.created_at,
       s.updated_at,
       il.entity_hash,
       s.last_seen,
       s.duplicate_count,
       s.requeued_from_state
FROM ingestion_logs il
JOIN ingestion_logs_stats s ON s.ingestion_log_id = il.id;

-- +goose Down

-- The columns on ingestion_logs hold every value, so nothing is copied.

DROP VIEW IF EXISTS v_ingestion_logs;

LOCK TABLE ingestion_logs IN ACCESS EXCLUSIVE MODE;
LOCK TABLE ingestion_logs_stats IN ACCESS EXCLUSIVE MODE;

DROP TRIGGER IF EXISTS ingestion_logs_copy_from_stats ON ingestion_logs_stats;
DROP FUNCTION IF EXISTS ingestion_logs_copy_from_stats();

DROP TRIGGER IF EXISTS update_ingestion_logs_stats_updated_at ON ingestion_logs_stats;
DROP TRIGGER IF EXISTS ingestion_log_state_object_type_counts_after_insert ON ingestion_logs_stats;
DROP TRIGGER IF EXISTS ingestion_log_state_object_type_counts_after_update ON ingestion_logs_stats;
DROP TRIGGER IF EXISTS ingestion_log_state_object_type_counts_after_delete ON ingestion_logs_stats;

-- +goose StatementBegin
CREATE TRIGGER ingestion_log_state_object_type_counts_after_insert
AFTER INSERT ON ingestion_logs
REFERENCING NEW TABLE AS new_rows
FOR EACH STATEMENT
EXECUTE FUNCTION ingestion_log_state_object_type_counts_on_insert();
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER ingestion_log_state_object_type_counts_after_update
AFTER UPDATE ON ingestion_logs
REFERENCING OLD TABLE AS old_rows NEW TABLE AS new_rows
FOR EACH STATEMENT
EXECUTE FUNCTION ingestion_log_state_object_type_counts_on_update();
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER ingestion_log_state_object_type_counts_after_delete
AFTER DELETE ON ingestion_logs
REFERENCING OLD TABLE AS old_rows
FOR EACH STATEMENT
EXECUTE FUNCTION ingestion_log_state_object_type_counts_on_delete();
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION rebuild_ingestion_log_state_object_type_counts()
RETURNS VOID AS $$
BEGIN
    LOCK TABLE ingestion_log_state_object_type_counts IN EXCLUSIVE MODE;
    DELETE FROM ingestion_log_state_object_type_counts;
    INSERT INTO ingestion_log_state_object_type_counts (state, object_type, n)
    SELECT state, COALESCE(object_type, ''), COUNT(*)
    FROM ingestion_logs
    WHERE state IS NOT NULL
    GROUP BY state, COALESCE(object_type, '');
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

ALTER TABLE ingestion_logs_stats DROP CONSTRAINT IF EXISTS ingestion_logs_stats_ingestion_log_id_fkey;
