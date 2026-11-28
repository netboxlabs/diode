-- +goose Up
-- Not idempotent and slow on purpose: a second run that does not wait for
-- the first fails on the existing table.
CREATE TABLE slow_migration_marker (id INTEGER);
SELECT pg_sleep(3);

-- +goose Down
DROP TABLE slow_migration_marker;
