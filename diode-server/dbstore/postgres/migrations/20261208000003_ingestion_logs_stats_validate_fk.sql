-- +goose NO TRANSACTION
-- +goose Up

-- Validates the foreign key the switch-over added as NOT VALID. The check
-- reads both tables but blocks neither readers nor writers, so it runs here,
-- outside the switch-over lock.

-- goose runs a NO TRANSACTION migration on one connection, so this holds
-- until the RESET.
SET statement_timeout = 0;

ALTER TABLE ingestion_logs_stats VALIDATE CONSTRAINT ingestion_logs_stats_ingestion_log_id_fkey;

RESET statement_timeout;

-- +goose Down

-- Nothing to undo: the constraint goes with the previous migrations.
