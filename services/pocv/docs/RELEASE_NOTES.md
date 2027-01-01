# pocv release notes

Newest first. Images are tagged `pocv-vX.Y.Z`.

## Ref-less credit-review expiry marks removed (migration 000014)

Data change (gap-025). Since #1016 the saga monitor's expiry mark (history `credit-review-expiry-requested`)
carries a random `ref`, and POCV classifies an answer as an expiry only when its reason carries that ref.

- **Migration 000014** runs when the service starts. It removes, from `HELD` sagas whose mark has no `ref`
  (written before refs existed), the `credit-review-expiry-requested`, `-resent` and `-stuck` entries. The
  monitor then sees a held saga past its SLA with no mark and queues a fresh expiry command with a ref on its
  next tick. It changes data only (no DDL), is idempotent and takes a 5 s lock timeout.
- **The down migration is a deliberate no-op** (`SELECT 1;`). The up removed obsolete marks that the monitor
  has since written again with a ref; there is nothing to restore, and re-creating a ref-less mark would
  recreate the bug (an answer taken for an operator's rejection). Rolling back is not a data-free step: once
  the database is at version 14 an image that does not embed the 000014 files cannot start
  (`no migration found for version 14`, docs/architecture/MIGRATIONS.md s.1). Roll back only to an image
  that carries the 000014 files, or restore the database from the backup taken before the deploy
  ([BACKUP_RESTORE.md](../../../docs/BACKUP_RESTORE.md)); the down file is not a recovery plan
  (MIGRATIONS.md s.4). The removed entries come back only by restoring a backup.
- **Mixed-version window**: a pod older than #1016 still running after 000014 could write a ref-less mark
  again. Its answer ends `CREDIT_REVIEW_REJECTED` and the saga still reaches `FAILED`. Let the rollout finish
  (old pods drain as the new image starts); the statement in
  [Re-running the cleanup](#re-running-the-cleanup) can be run again safely if an old pod wrote after it.

### Re-running the cleanup

A migration runs only once per database, so to repeat the cleanup run this statement with `psql` against the
pocv database. It is the body of 000014's up file (a test runs this block against Postgres and checks that it
gives the same result as the migration and that a second run changes nothing, so the two cannot drift).

```sql
BEGIN;
SET LOCAL lock_timeout = '5s';

UPDATE saga_instances s
SET history = COALESCE((
    SELECT jsonb_agg(t.e ORDER BY t.ord)
    FROM jsonb_array_elements(s.history) WITH ORDINALITY AS t(e, ord)
    WHERE t.e->>'event' NOT IN ('credit-review-expiry-requested', 'credit-review-expiry-resent', 'credit-review-expiry-stuck')
), '[]'::jsonb)
WHERE s.status = 'HELD'
  AND CASE WHEN jsonb_typeof(s.history) = 'array' THEN EXISTS (
    SELECT 1 FROM jsonb_array_elements(s.history) AS m(e)
    WHERE m.e->>'event' = 'credit-review-expiry-requested' AND COALESCE(m.e->>'ref', '') = ''
  ) ELSE false END;

COMMIT;
```

