# Backup and restore of the per-service Postgres databases

Runbook, recovery targets and the record of the one restore drill that has been run. Migration
rules: [architecture/MIGRATIONS.md](architecture/MIGRATIONS.md). Postgres standards:
[architecture/POSTGRES_STANDARDS.md](architecture/POSTGRES_STANDARDS.md).

## 1. What is backed up

One Postgres cluster holds one database per service (`tmf_<service>_db`, created by
`scripts/db-init.sql`; party-management uses `tmf_party_db`, the compose `POSTGRES_DB`). The services
own their data; there is no cross-database foreign key. In the GitOps deployment Postgres runs
outside the Kubernetes cluster (docs/KUBERNETES.md), so the cluster-side tooling is not what backs it up.

Out of scope here: RabbitMQ (the topology is recreated from `scripts/rabbitmq/definitions.json`;
messages in flight are not backed up), Valkey/Redis (cache), the secrets store.

## 2. Recovery targets (RECOMMENDATIONS, not decided by the owner)

The owner has not set RPO/RTO. The values below are proposals, recorded as a decision on task
`real-backup-restore-migration-policy`; the owner should confirm or change them. RPO is how much
committed data may be lost, RTO how long the service may be down.

| Tier | Databases | Why | Recommended RPO | Recommended RTO |
|------|-----------|-----|-----------------|-----------------|
| 1, records of customers, orders and money | customer, party, order-management, order-decomposition, product-inventory, service-inventory, resource-inventory, billing-invoicing, account-payment, quote, agreement, pocv, shopping-cart | Not reconstructible from elsewhere | **15 minutes** | **4 hours** |
| 2, rebuildable or reference data | catalog, service-catalog, pricing, configurator, geo-address, credit-check, rating, and the rest | Reloaded from seeds/imports, or low change rate | **24 hours** | **8 hours** |

**What is achievable today.** The script in this repository takes logical dumps (`pg_dump`), so the
RPO is the interval between two backups, not 15 minutes: run it **at least every 6 hours (RPO up to
6 h, tier 1) and daily (tier 2)** until point-in-time recovery exists. Meeting 15 minutes needs
continuous WAL archiving and PITR on the production Postgres (a managed service's PITR, or
pgBackRest/WAL-G/an operator): that is infrastructure work, listed in s.8 and not done. RTO is dominated by data size and is
only measured for the drill's tiny data (s.7); re-measure it on production-size data before the
owner relies on 4 hours.

Not one point in time: databases are dumped one after another, each consistently. After a restore the
services may disagree by up to the length of the backup run (outbox events published but not in
the restored database, or the reverse), see s.6.

## 3. The tool

`scripts/pg-backup.sh` (tests: `scripts/pg-backup.test.sh`, stubs for the Postgres tools):

```sh
scripts/pg-backup.sh backup  <dir>   # every tmf_*_db as <db>.dump (pg_dump -Fc), globals.sql, manifest.txt, SHA256SUMS
scripts/pg-backup.sh verify  <dir>   # checksums
scripts/pg-backup.sh restore <dir>   # verify, then restore each dump
```

* Connection: the libpq variables (`PGHOST`, `PGPORT`, `PGUSER`, `PGPASSWORD`, `PGSSLMODE`);
  superuser or the database owner role. Or `PG_EXEC="docker exec -i -u postgres <container>"` to
  run the tools inside the Postgres container (matching server version; used in the drill).
  Client tools must be the server's major version or newer for `backup`.
* `manifest.txt` records the time, server version and each database's `schema_migrations` version.
* Files are mode 600 (`globals.sql` has role password hashes). **Encrypt and copy the directory off
  the Postgres host** (object storage with versioning, retention of your choice: at least 7 daily and 4 weekly
  copies is recommended); a backup on the volume it protects is not a backup.
* Restore refuses, before changing anything, when a target database already holds objects (tables, views, materialized views, sequences, foreign tables, functions and procedures, enum, composite, domain and range types, or a schema other than `public`; objects of an extension do not count; large objects, publications and event triggers are not counted, so a database holding only those is treated as empty);
  `RESTORE_REPLACE=1` drops that database first. `RESTORE_GLOBALS=1` replays `globals.sql` (roles; needed
  on a new cluster; "role already exists" errors are expected). Restore keeps object owners, so the
  application roles must exist (replay globals, or create them).

Schedule (example, a cron or Kubernetes CronJob running with the credentials of a backup role):
`0 */6 * * * PGHOST=... scripts/pg-backup.sh backup /backups/$(date -u +%Y%m%dT%H%M%SZ)` then the
off-host copy, then an alert if the run fails or the newest backup is older than the RPO.

## 4. Backup procedure

1. `scripts/pg-backup.sh backup <dir>`; it exits non-zero on any failure.
2. `scripts/pg-backup.sh verify <dir>`; copy off-host, encrypted.
3. For a risky deploy (a lossy or contract migration, MIGRATIONS.md s.3), take an extra backup
   immediately before and stop the writers first for a clean cut (scale the services to 0): the
   outbox relays keep updating rows otherwise.

## 5. Restore procedure (empty or new cluster)

1. **Stop the services** that use the databases (scale to 0 / `docker compose stop <services>`), so
   nothing starts against a half-restored cluster and no outbox relay publishes. **Close ingress and the
   BFF now** and keep them closed through steps 2 to 5 until step 6 has finished: a customer erased
   after the backup must not be reachable at any point of the restore, not only inside step 6.
2. Start an **empty** Postgres of the same major version (or newer). Compose: `docker compose up -d
   postgres`; `db-init.sql` creates the empty databases. **Wait until it accepts TCP connections**
   (`pg_isready -h 127.0.0.1`), not just the socket: the image's entrypoint runs a temporary server
   first and restarts, and a restore started in between fails with "the database system is shutting down"
   (this happened in the drill; the script then stopped before changing anything).
3. `RESTORE_GLOBALS=1 scripts/pg-backup.sh restore <dir>` (drop `RESTORE_GLOBALS` if the roles exist).
   Add `RESTORE_REPLACE=1` only to overwrite databases that hold data, and only on purpose.
   A single database: put only its `.dump` (with its line in a fresh `SHA256SUMS`) in a directory.
   **If the restore stops midway** (a failing `pg_restore`, a lost connection): the databases are restored
   one after the other, each in a single transaction. The databases before the failing one stay restored
   and populated; the failing one was rolled back and is left empty (it exists, holds nothing); the ones
   after it were not touched. Do not start any service. Fix the cause (the error is printed), then run
   the same command again: it refuses ("already holds N objects") because the earlier databases are
   populated, and changes nothing. To finish, rerun with `RESTORE_REPLACE=1`: it drops and restores the
   earlier databases again (their data is the same backup, nothing is lost) and restores the rest. To
   skip redoing them, put only the remaining `.dump` files (with a fresh `SHA256SUMS`) in a new directory.
4. **Check** (s.6) before starting any service. Ingress and the BFF are still closed (step 1).
5. Start the services (ingress and the BFF stay closed until step 6 finishes). Each runs `Up()`: a backup from an older release is migrated forward; a
   backup at the current version is a no-op (`no change`).
6. **Replay the erasure journal before opening traffic.** A restore brings erased customers back and
   rolls back the ledgers that record the erasures, so every erasure made after the backup is missing
   from the restored databases. Keep ingress and the BFF closed, then run the command **`erasure-replay`**
   (in the customer-management image, `/app/erasure-replay`; runbook: [ERASURE_RUNBOOK.md](ERASURE_RUNBOOK.md) s.6)
   against the **erasure journal**, a write-once (object lock) bucket next to the off-host backups, outside Postgres and untouched by the
   restore ([architecture/PERSONAL_DATA.md](architecture/PERSONAL_DATA.md) section 4.11). It needs `POSTGRES_URL` of the
   restored customer database, the separate **read-only replay credential** (`ERASURE_JOURNAL_*`; the services'
   append-only credential cannot read), `ERASURE_LEDGER_KEY`, `ERASURE_REF_KEY` and `ERASURE_EXPECTED_SERVICES`.
   The customer-management service must be running (step 5): it relays the `evt.customer.deleted` events the command
   writes to its outbox. The command first reads the **void entries** and skips every voided request, then
   re-deletes every other journaled customer that reappeared, including one whose request was
   journaled but never confirmed (a committed intent is completed, not skipped), restores the completion-ledger row, and
   returns (`-wait`, default 30 minutes) when every expected service has confirmed. **Exit 0: open
   traffic.** Exit 1: a service did not confirm in time, or the replay failed (idempotent: run it again). Exit 3: the journal
   holds objects it ignored (bad signature, unknown key version): investigate, then `-accept-rejected`. A delete marker in the bucket
   stops it. If `ERASURE_LEDGER_KEY` is lost: `-ledger-key-lost` (incident, see the runbook). Without the journal, erasures after the newest backup cannot be replayed: see section
   4.11, item 6. PITR is not required for this.

## 6. Verification after a restore

* Row counts and a sample of business rows per database against what the manifest/monitoring expect.
* `SELECT version, dirty FROM schema_migrations` equals the manifest's version, `dirty = f`.
* Services start; logs show `database migrations applied successfully` and no error; readiness
  (`/readyz`) is 200.
* **Event consistency (not drilled):** `outbox_events` rows that were still pending at backup time
  are published again (consumers must tolerate duplicates, as for any redelivery); events published
  after the backup are known to other services but not to the restored one. For tier 1, compare
  order/customer ids across order-management, order-decomposition, billing and the inventories for
  the window since the backup time, and replay or re-enter what is missing. Purge or recreate the
  RabbitMQ queues if their messages predate the restored state.
* **Erasures (needs the erasure journal):** every journaled customer that was not voided is gone again in every database
  (the replay of s.5 step 6 reports it); a customer that was erased after the backup must not be
  visible through any API before that replay has finished.
* A code version **older** than the restored database cannot start (`no migration found for version N`, checked on
  golang-migrate 4.20.1): deploy the release that matches the backup's version, or newer.

## 7. Drill record (2026-12-28, task `real-backup-restore-migration-policy`)

Isolated compose project `tmfbrdrill` (own images, containers, network and volumes, removed
afterwards): postgres 15 (the repository's image), rabbitmq, appointment. Artifacts: `.smoke/brdrill/` of the task
worktree (not committed).

1. Data: two appointments (and their work orders and outbox events) booked through the REST API,
   a marker row in `tmf_customer_db`. Row counts and a row hash (md5 of every row) per table taken, service stopped.
2. `PG_EXEC="docker exec -i -u postgres tmfbrdrill-postgres" scripts/pg-backup.sh backup .smoke/brdrill/backup`:
   27 databases, 140 KB, a few seconds (tiny data). appointment at migration version 5.
3. Destroy: `docker compose down -v`; no volume left.
4. New empty postgres from the same image; `restore`: 27 databases in 59 s (almost all of it per-call
   `docker exec` overhead; not a measure of production restore time).
5. Verified: identical counts and row hashes for appointments, work_orders, technicians, outbox_events,
   `audit.logged_actions` rows; `schema_migrations` 5, not dirty; customer marker row present; audit
   triggers present; appointment started: the log shows `database migrations applied successfully`,
   no error, still 2 technicians (the crew seed did not duplicate) and the API returned the same appointment ids.
6. Re-running `restore` against the restored cluster was refused (`tmf_appointment_db already holds 8
   tables`), exit 1, nothing changed.

Not verified: PITR, restore on a new cluster with different roles (`RESTORE_GLOBALS` replay against a real
role set), production data volumes and therefore the RTO, restoring to a managed Postgres (version/extension limits),
the event reconciliation of s.6, a cron/CronJob schedule, off-host copy and encryption.

## 8. On hold: GitOps / cluster side

`tmf-gitops` work is paused by the owner's decision (2026-12-24), so nothing below is done or planned
in that repository for now:

* scheduled backups in the cluster (a CronJob or the Postgres operator's scheduled backup);
* continuous WAL archiving and point-in-time recovery, which are what make the 15-minute RPO
  reachable;
* off-host backup storage, encryption keys, retention and lifecycle rules as code;
* the **erasure journal bucket** (versioned, object lock, retention of at least 90 days and the ledger
  retention of PERSONAL_DATA.md 4.5, an append-only service credential, a separate read-only replay
  credential, the `ERASURE_LEDGER_KEY` secret and its escrow; section 4.11), next to the off-host backup storage;
* backup-age and failure alerts;
* a periodic restore drill (for example monthly, into a scratch namespace).

Until they exist, the backups are run by an operator with `scripts/pg-backup.sh` as in s.3.
