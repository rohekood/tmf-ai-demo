# Architecture: Database migration rules (expand/contract)

Rules for every file in a service's `migrations/` folder (naming and execution:
[POSTGRES_STANDARDS.md](POSTGRES_STANDARDS.md) s.1). Recovery from a bad migration: restore from a
backup ([BACKUP_RESTORE.md](../BACKUP_RESTORE.md)); the down files are not a recovery plan (s.4).

## 1. What golang-migrate does

Every service runs `migrate.Up()` on startup (`migrate.go` in its repository package, migrations
embedded in the binary). The facts below were checked against golang-migrate v4.20.1 on Postgres 15
(a throwaway program, 2026-12-28); the quoted messages are the library's.

| Fact | Consequence |
|------|-------------|
| The database stores **one number**, the last applied version, in `schema_migrations (version, dirty)`. `Up` applies the files with a version **above** it, in order. | A migration with a version lower than the stored one is **never applied**, and nothing says so (`no change`). |
| It does not store or compare a checksum of an applied file. | Editing an applied file changes nothing on databases that ran it and is not detected. New databases get the edited text: the two diverge. |
| A failed file leaves `dirty = true` at that version and its statements are rolled back (checked: the table created before the failing statement was not left behind; statements that cannot run in a transaction, such as `CREATE INDEX CONCURRENTLY`, do not belong in a multi-statement file). `Up` then refuses: `Dirty database version 4. Fix and force version.` | The service does not start until a human has repaired the schema and cleared the flag (`migrate force <version>`, after checking by hand which statements took effect). |
| A database whose version is above the newest file the binary embeds (older code, newer database) fails: `no migration found for version 9`. | Rolling the code back past a migration, without rolling the database back, stops the service from starting. |
| Concurrent runs (several replicas starting together) are serialised by the postgres driver's advisory lock (library behaviour, not re-tested here). | Starting N replicas is safe; the first one migrates, the others find `no change`. |

## 2. Never edit or renumber a merged migration

* **A migration that has been merged to `main` is immutable.** To change the schema, add a new file
  with the next version. Never edit its SQL, rename it, renumber it or reuse its number: the
  databases that ran it keep the old result and never see the edit (table above).
* **Two open PRs that pick the same number.** Both branch from the same `main`, so both take the
  next free number `N`. The first merges and deploys: databases are now at `N`. The second must not
  merge as it is: two files with version `N` is an error at best, and a file numbered at or below `N`
  that gets merged after the deploy is **skipped on every database that already ran `N`**, without
  a message (s.1). So the PR that merges second renumbers its files to the next free number
  **before it merges**: rebase on `main`, `ls migrations/`, rename both `.up.sql` and `.down.sql`,
  re-run the migration tests. Gaps in the numbering are fine; duplicates and out-of-order merges are not.
  A reviewer compares the highest version on `main` with the PR's files before approving.
* **A number that already reached a shared database is burned**, even if its PR was reverted: revert
  with a new, higher migration that undoes it.
* **If a lower version was merged by mistake** (skipped in production): do not edit the stored
  version downwards. Add a new, higher migration that contains the same statements, written
  idempotently (`CREATE TABLE IF NOT EXISTS`, `ADD COLUMN IF NOT EXISTS`, ...), and delete nothing.

### The one exception: removing fixture data from an applied file

Two merged changes edited `000001_init_schema.up.sql` after it was applied:
appointment (#796, removed the seeded technicians `TECH-001`/`TECH-002`) and resource-allocation
(#798, removed the seeded port, VLAN and ONT pools). Editing is acceptable only when **all** of
these hold:

1. The edit removes **seed or fixture rows (DML)** that stand-in or demo data inserted. It changes
   no table, column, index, constraint, trigger or function (no DDL): the schema every database ends
   up with is identical before and after the edit.
2. The data does not belong in a production database, and a new database must not receive it (the
   file is the only place that would put it there).
3. The edit leaves a comment where the statements were, saying what they used to insert and that
   databases that ran them keep the rows.
4. The consequence for existing databases is written down as an **operator step** (who removes the
   rows and how) in the service's `docs/ARCHITECTURE.md`, because the edit will never run there. Appointment's
   section "Seeded crew" is the model.
5. The PR says so in its description.

Everything else, including data fixes that belong in production (a corrected reference row, a
backfill), is a new migration. A fixture removal that is also wanted on databases that already ran
the file is a new migration too (`DELETE ... WHERE id IN (...)`), unless an operator removes the rows
by hand as in the precedents.

## 3. Expand/contract: old and new code share the schema

During a rolling deploy (and a rollback) **two versions of a service run against one schema**: the
new pods migrate at start while the old pods still serve, and a rollback starts old code on the new
schema. Every migration must therefore be safe for the previous release of the code, and the code
must be safe on the schema of the next migration. Split a breaking change in releases:

| Step | Release | Schema | Code |
|------|---------|--------|------|
| **Expand** | N | Add the new thing beside the old one: nullable column or one with a default, new table, new index, new constraint added `NOT VALID` | Still reads and writes only the old thing |
| **Migrate** | N+1 | (backfill in batches, as its own migration or a job) | Writes **both**, reads the new one, falls back to the old |
| **Contract** | N+2 | Drop the old column/table, set `NOT NULL`, `VALIDATE CONSTRAINT` | Reads and writes only the new one |

N+2 ships only when N+1 is on every replica and no rollback to N is wanted any more. The same rules
as a checklist for a migration PR:

* **Safe in the expand step**: `ADD COLUMN` nullable or with a constant default (no table rewrite on
  Postgres 11+), `CREATE TABLE`, `CREATE INDEX` (large tables: `CONCURRENTLY`, in a file of its own),
  `ADD CONSTRAINT ... NOT VALID` then `VALIDATE CONSTRAINT` in a later file, widening a column
  (`varchar(255)` to a longer one).
* **Unsafe while old code runs** (contract step only): `DROP COLUMN`/`DROP TABLE`, `RENAME` of a
  column or table (the old code breaks at once: add the new name, copy, drop later), `SET NOT NULL`
  on a column the old code does not fill, narrowing a type, a new `CHECK` or unique constraint the old
  code can violate, changing the meaning of a value in place.
* **Locks**: DDL that needs `ACCESS EXCLUSIVE` queues behind long transactions and blocks everything
  behind it. Set `lock_timeout` in the file (`SET LOCAL lock_timeout = '5s'`) so a migration fails
  fast instead of stalling every replica's startup; the pod restarts and retries.
* **Outbox and events**: the schema of `outbox_events` rows and of events is a contract with other
  services; an event payload change follows the same expand/contract steps (add fields, never
  repurpose one).
* **Each migration is one deployable step**: do not put expand and contract of the same thing in one
  release; do not rely on "the old pods will be gone by then".
* The audit trigger (POSTGRES_STANDARDS.md s.5) goes on every new table in the same file that creates it.

An irreversible change that cannot be split (a lossy type change, a data merge) needs: a backup
taken right before the deploy (restore drill: [BACKUP_RESTORE.md](../BACKUP_RESTORE.md)), a
maintenance window agreed with the owner, and a note in the PR that rollback means restore.

## 4. Down migrations

* Every version has a `.down.sql`, but **services only ever run `Up`**. A down file is a convenience
  for a developer's database and for a tested rollback of an expand step; it is not the way to undo a
  production release.
* A down file that **drops data** (`DROP TABLE`, `DROP COLUMN`, deleting rows that the older schema
  cannot hold) is allowed, but it must say so: a first-line comment `-- LOSSY: <what is lost>`, and
  the PR and the service's docs say that rolling back past this version needs a backup first.
  Examples: appointment `000004` (deletes the cancelled appointments and work orders the older schema
  cannot represent), appointment `000005` (drops the shift and area tables).
* A migration that cannot be reversed at all makes its down file fail loudly (pocv raises
  `irreversible` for `000001` and `000003`) rather than doing nothing, so nobody believes it ran. A
  deliberate no-op down (party-management's data cleanup) is stated in the release notes.
* Never run `migrate down` or `force` against a shared database without a verified backup taken
  immediately before and a second person's agreement. After a restore, the stored version is the
  backup's: the next start applies every newer file again (that is the point, see
  [BACKUP_RESTORE.md](../BACKUP_RESTORE.md) s.6).

## 5. Review checklist

1. New files only; no edit to a merged migration (or the five-point exception in s.2).
2. Next free version on the current `main`, `.up.sql` and `.down.sql` both present.
3. Safe for the previous release of the code (s.3); destructive steps are in a later release.
4. `-- LOSSY:` comment on a data-dropping down file; operator step documented.
5. Audit trigger on new tables; `lock_timeout` on DDL that locks.
6. The service's migration test applies the files on a real Postgres from scratch (the existing
   `migrate_test.go` of each service) and, for a data-changing migration, from the previous version
   with rows in place.
