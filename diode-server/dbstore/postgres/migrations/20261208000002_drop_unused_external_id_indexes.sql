-- +goose NO TRANSACTION
-- +goose Up

-- No query filters or joins on changes.external_id or change_sets.external_id;
-- both columns are only written and returned. Their indexes still cost every
-- insert a page read and write: the keys are random UUIDs, so each insert
-- lands on a random leaf page and the whole index is the working set. On
-- large databases these two indexes cause most of the reconciler's disk reads.
--
-- idx_ingestion_logs_external_id stays: deviation and ingestion log lookups by
-- external ID use it.
--
-- CONCURRENTLY keeps inserts into changes and change_sets running during the
-- drop. It cannot run in a transaction, hence NO TRANSACTION.

DROP INDEX CONCURRENTLY IF EXISTS idx_changes_external_id;

DROP INDEX CONCURRENTLY IF EXISTS idx_change_sets_external_id;

-- +goose Down

-- An interrupted CREATE INDEX CONCURRENTLY leaves an invalid index under the
-- name, which IF NOT EXISTS would keep. Drop it first, so a rerun rebuilds it.

DROP INDEX CONCURRENTLY IF EXISTS idx_changes_external_id;

CREATE INDEX CONCURRENTLY idx_changes_external_id ON changes (external_id);

DROP INDEX CONCURRENTLY IF EXISTS idx_change_sets_external_id;

CREATE INDEX CONCURRENTLY idx_change_sets_external_id ON change_sets (external_id);
