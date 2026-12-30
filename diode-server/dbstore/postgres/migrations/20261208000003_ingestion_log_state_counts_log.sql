-- +goose Up

-- The triggers of ingestion_log_state_object_type_counts append their
-- per-statement deltas to ingestion_log_state_object_type_counts_log, a plain
-- insert that takes no row another transaction can hold. So no writer holds a
-- counter cell, and an ingest transaction and the auto-apply claim, which lock
-- the same ingestion logs, cannot deadlock through one. The reconciler calls
-- fold_ingestion_log_state_object_type_counts_log() on a ticker (by default
-- every second), in batches until the log is empty; each call moves a batch
-- of committed log entries into the counters. The counters lag the ingestion
-- logs by about one tick, and longer while a large log drains.
--
-- Rolling updates: reconcilers of the previous release run against these
-- functions without a ticker. Their writes still reach the log through the
-- triggers, so no change is lost; the counters they read stand still until a
-- reconciler of this release folds the log, or a rebuild recounts the
-- counters and purges the log. Where each database migrates on its own and a
-- rollout stops part way, a migrated database's log grows until then, and the
-- first fold catches it up. The functions keep their names and signatures,
-- so no old call fails. The recount that ends this migration locks the
-- counters, so writes to ingestion_logs wait until it commits.

-- The recount scans every ingestion log, which can take longer than the
-- session's statement_timeout on a large database. Lift it for this
-- migration's transaction only.
SET LOCAL statement_timeout = '30min';

-- +goose StatementBegin
-- Append-only: no unique key beyond the identity, so concurrent writers never
-- conflict. The primary key only gives the table a replica identity, so
-- logical replication can publish the fold's deletes. The fold empties the
-- table every tick, so vacuum would try to cut its empty tail on every run,
-- which takes an ACCESS EXCLUSIVE lock that a writer's trigger insert waits
-- for; vacuum_truncate = false leaves the tail for the next inserts instead.
CREATE TABLE IF NOT EXISTS ingestion_log_state_object_type_counts_log (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    state       INT4   NOT NULL,
    object_type TEXT   NOT NULL,
    delta       BIGINT NOT NULL
) WITH (vacuum_truncate = false);
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ingestion_log_state_object_type_counts_on_insert()
RETURNS TRIGGER AS $$
BEGIN
    INSERT INTO ingestion_log_state_object_type_counts_log (state, object_type, delta)
    SELECT state, COALESCE(object_type, ''), COUNT(*)
    FROM new_rows
    WHERE state IS NOT NULL
    GROUP BY state, COALESCE(object_type, '');
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ingestion_log_state_object_type_counts_on_update()
RETURNS TRIGGER AS $$
BEGIN
    WITH deltas AS (
        SELECT state, COALESCE(object_type, '') AS object_type, -COUNT(*) AS delta
        FROM old_rows
        WHERE state IS NOT NULL
        GROUP BY state, COALESCE(object_type, '')
        UNION ALL
        SELECT state, COALESCE(object_type, ''), COUNT(*)
        FROM new_rows
        WHERE state IS NOT NULL
        GROUP BY state, COALESCE(object_type, '')
    )
    INSERT INTO ingestion_log_state_object_type_counts_log (state, object_type, delta)
    SELECT state, object_type, SUM(delta)
    FROM deltas
    GROUP BY state, object_type
    HAVING SUM(delta) <> 0;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ingestion_log_state_object_type_counts_on_delete()
RETURNS TRIGGER AS $$
BEGIN
    INSERT INTO ingestion_log_state_object_type_counts_log (state, object_type, delta)
    SELECT state, COALESCE(object_type, ''), -COUNT(*)
    FROM old_rows
    WHERE state IS NOT NULL
    GROUP BY state, COALESCE(object_type, '');
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

-- +goose StatementBegin
-- Moves about max_entries of the oldest committed log entries into the
-- counters and returns how many entries it moved, so a call takes a bounded
-- time however long the log is. It moves more than max_entries only when
-- entries with ids below the batch's highest commit after it read that id.
-- One statement deletes the entries it takes and adds their sums to the
-- counters, so a reader sees either both or neither. A writer's uncommitted
-- entries are invisible to it, and a writer never touches the rows it
-- deletes, so neither waits for the other. Only a fold or a rebuild locks
-- counter cells. A fold that finds another fold or a rebuild running returns
-- 0 at once: the next tick folds what it left. A decrement of a missing cell
-- creates it with a negative count; a cell goes missing only through drift
-- outside these functions, which a rebuild repairs.
CREATE OR REPLACE FUNCTION fold_ingestion_log_state_object_type_counts_log(max_entries INT)
RETURNS BIGINT AS $$
DECLARE
    cutoff BIGINT;
    folded BIGINT;
BEGIN
    IF NOT pg_try_advisory_xact_lock(hashtext('ingestion_log_state_object_type_counts_log'), 0) THEN
        RETURN 0;
    END IF;

    -- The fold commits its delete and its counter bump together, so a crash
    -- that loses the commit loses both and the next fold redoes them. It need
    -- not wait for its WAL to reach the disk, which under heavy ingest can
    -- take longer than a tick.
    PERFORM set_config('synchronous_commit', 'off', true);

    -- A range delete, not a join with the batch: a join plan cached while the
    -- log was almost empty takes quadratic time on the next burst.
    SELECT MAX(id) INTO cutoff
    FROM (
        SELECT id
        FROM ingestion_log_state_object_type_counts_log
        ORDER BY id
        LIMIT max_entries
    ) oldest;

    WITH taken AS (
        DELETE FROM ingestion_log_state_object_type_counts_log
        WHERE id <= cutoff
        RETURNING state, object_type, delta
    ), sums AS (
        SELECT state, object_type, SUM(delta) AS delta, COUNT(*) AS entries
        FROM taken
        GROUP BY state, object_type
    ), bumped AS (
        INSERT INTO ingestion_log_state_object_type_counts (state, object_type, n)
        SELECT state, object_type, delta
        FROM sums
        WHERE delta <> 0
        ORDER BY state, object_type
        ON CONFLICT (state, object_type)
        DO UPDATE SET n = ingestion_log_state_object_type_counts.n + EXCLUDED.n
    )
    SELECT COALESCE(SUM(entries), 0) INTO folded FROM sums;

    RETURN folded;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

-- +goose StatementBegin
-- Replaces the counters with a count of ingestion_logs and drops the log.
-- One statement reads the count and deletes the log entries, from the same
-- snapshot, so an entry is either counted or kept, never both. Waits for a
-- running fold and makes later folds skip until it commits. The table lock
-- waits for a transaction whose trigger bumped a counter cell before this
-- migration committed, so the count includes its rows instead of overwriting
-- its bump; writers that log their changes never take it.
CREATE OR REPLACE FUNCTION rebuild_ingestion_log_state_object_type_counts()
RETURNS VOID AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(hashtext('ingestion_log_state_object_type_counts_log'), 0);
    LOCK TABLE ingestion_log_state_object_type_counts IN EXCLUSIVE MODE;

    WITH purged AS (
        DELETE FROM ingestion_log_state_object_type_counts_log
    ), truth AS (
        SELECT state, COALESCE(object_type, '') AS object_type, COUNT(*) AS n
        FROM ingestion_logs
        WHERE state IS NOT NULL
        GROUP BY state, COALESCE(object_type, '')
    ), cells AS (
        SELECT state, object_type FROM ingestion_log_state_object_type_counts
        UNION
        SELECT state, object_type FROM truth
    )
    INSERT INTO ingestion_log_state_object_type_counts (state, object_type, n)
    SELECT c.state, c.object_type, COALESCE(t.n, 0)
    FROM cells c
    LEFT JOIN truth t USING (state, object_type)
    ORDER BY c.state, c.object_type
    ON CONFLICT (state, object_type) DO UPDATE SET n = EXCLUDED.n;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

-- A log left behind by an earlier Down holds entries that its recount
-- already counted and entries of writers that straddled it, which it missed;
-- only a recount tells them apart, and it also empties the log.
SELECT rebuild_ingestion_log_state_object_type_counts();

-- +goose Down

-- The synchronous bodies of the migrations 20260528000001 (insert,
-- update), 20261123000001 (delete) and 20260525000001 (rebuild), and a
-- recount, since the counters miss the entries still in the log.
--
-- The log table stays. A writer whose trigger started with the log body
-- before this Down commits inserts into the log after it, and would fail if
-- the table were gone. The counters miss that writer's change until the next
-- rebuild recounts them, at the latest the rebuild that ends a later Up; its
-- log entry stays behind until then.
--
-- FIXME: a Down that runs during ingest can leave the counters wrong, until
-- the next rebuild recounts them:
--   - Double count: the restored rebuild does not take the advisory lock. A
--     fold that starts during the recount waits for the counter table, then
--     adds entries that the recount already counted.
--   - Missed writes: until this Down commits, writers still append to the
--     log. The counters miss every write that commits after the recount takes
--     its snapshot, not only the writer described above.

-- For the recount, as in the Up.
SET LOCAL statement_timeout = '30min';

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ingestion_log_state_object_type_counts_on_insert()
RETURNS TRIGGER AS $$
BEGIN
    INSERT INTO ingestion_log_state_object_type_counts (state, object_type, n)
    SELECT state, COALESCE(object_type, '') AS object_type, COUNT(*)
    FROM new_rows
    WHERE state IS NOT NULL
    GROUP BY state, COALESCE(object_type, '')
    ORDER BY state, object_type
    ON CONFLICT (state, object_type)
    DO UPDATE SET n = ingestion_log_state_object_type_counts.n + EXCLUDED.n;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ingestion_log_state_object_type_counts_on_update()
RETURNS TRIGGER AS $$
BEGIN
    WITH deltas AS (
        SELECT state, COALESCE(object_type, '') AS object_type, -COUNT(*) AS delta
        FROM old_rows
        WHERE state IS NOT NULL
        GROUP BY state, COALESCE(object_type, '')
        UNION ALL
        SELECT state, COALESCE(object_type, ''), COUNT(*)
        FROM new_rows
        WHERE state IS NOT NULL
        GROUP BY state, COALESCE(object_type, '')
    ),
    net AS (
        SELECT state, object_type, SUM(delta) AS delta
        FROM deltas
        GROUP BY state, object_type
        HAVING SUM(delta) <> 0
    )
    INSERT INTO ingestion_log_state_object_type_counts (state, object_type, n)
    SELECT state, object_type, delta FROM net
    ORDER BY state, object_type
    ON CONFLICT (state, object_type)
    DO UPDATE SET n = ingestion_log_state_object_type_counts.n + EXCLUDED.n;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION ingestion_log_state_object_type_counts_on_delete()
RETURNS TRIGGER AS $$
BEGIN
    PERFORM 1
    FROM ingestion_log_state_object_type_counts c
    WHERE (c.state, c.object_type) IN (
        SELECT state, COALESCE(object_type, '')
        FROM old_rows
        WHERE state IS NOT NULL
    )
    ORDER BY c.state, c.object_type
    FOR UPDATE OF c;

    WITH deltas AS (
        SELECT state, COALESCE(object_type, '') AS object_type, COUNT(*) AS n
        FROM old_rows
        WHERE state IS NOT NULL
        GROUP BY state, COALESCE(object_type, '')
    )
    UPDATE ingestion_log_state_object_type_counts c
    SET n = c.n - d.n
    FROM deltas d
    WHERE c.state = d.state AND c.object_type = d.object_type;
    RETURN NULL;
END;
$$ LANGUAGE plpgsql;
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

DROP FUNCTION IF EXISTS fold_ingestion_log_state_object_type_counts_log(INT);
SELECT rebuild_ingestion_log_state_object_type_counts();
