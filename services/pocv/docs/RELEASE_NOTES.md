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
  recreate the bug (an answer taken for an operator's rejection). Rolling back the image needs no data step; the removed entries come back only by restoring a backup.
- **Mixed-version window**: a pod older than #1016 still running after 000014 could write a ref-less mark
  again. Its answer ends `CREDIT_REVIEW_REJECTED` and the saga still reaches `FAILED`. Let the rollout finish
  (old pods drain as the new image starts); the UPDATE can be run again safely if an old pod wrote after it.
