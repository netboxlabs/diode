---
paths:
  - "diode-server/dbstore/postgres/migrations/*.sql"
---

# SQL migrations: old pods run against the new schema

Diode upgrades are rolling. A new reconciler pod runs pending migrations at
startup, and **old pods** keep serving until the rollout replaces them. If a
migration fails, the new pod exits and old pods keep running against the
migrations that did apply. Downstream builds vendor these migrations unchanged
and run them the same way across many tenants. So every migration keeps the
previous release's code working.

- **Additive by default.** Add tables, indexes, nullable columns, and columns
  with a default: old pods ignore them.
- **Destructive changes span two releases.** Release N switches the code off a
  column or table; release N+1 drops it. Destructive means drop, rename, type
  change, or a new constraint on data old pods write.
- **A destructive change in one release** is acceptable only when old pods'
  failures are transient and lose no data, e.g. the failed write is retried by
  a new pod. State that reasoning in the migration's comment.
- **Backfill in two phases.** The migration backfills existing rows; a
  catch-up pass after the rollout covers rows old pods wrote past the
  migration's high-water mark. Both passes overlap new pods' writes: make them
  idempotent and free of lost updates. Add `NOT NULL` to a backfilled column
  in a later release, after the catch-up.
