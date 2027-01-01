// Package erasure is the shared consumer kit of the GDPR erasure contract
// (docs/architecture/PERSONAL_DATA.md section 4). Every service that consumes
// evt.customer.deleted builds its erase from the same parts, so the mechanics are uniform:
//
//   - ids.go: the tombstone id (erased-<uuid v4>) and the customer id validation (4.4, 4.3);
//   - keys.go: ERASURE_REF_KEY and ERASURE_LEDGER_KEY, loaded once, refused unless APP_ENV is dev, development, test or local when
//     missing; the customer_ref HMAC (4.5);
//   - handler.go: the consumer wrapper that maps a malformed body to rabbitmq.Permanent and any
//     other failure to a retry (4.3);
//   - sql.go and sql/: the migration snippets and statements (tombstone ledger, audit redaction,
//     outbox scrub and its terminal status) (4.5, 4.8, 4.9), tested against real Postgres. The
//     audit redaction has an opt-in indexed lookup: AuditRedactIndexMigrations renders the
//     single-statement CREATE INDEX CONCURRENTLY files and AuditRedactConfig.IndexedLookup re-renders
//     the function to use them;
//   - confirmation.go: the evt.privacy.customer.erased event and its publisher (4.10);
//   - journal.go, replay.go, guard.go: the erasure journal writer, the replay reader and the
//     void-versus-retry guard (4.11), over the ObjectAppender and ObjectReader ports. The adapter
//     for the decided store, a write-once S3 bucket, is s3journal, a module of its own
//     (tmf/pkg/erasure/s3journal) so that the S3 client is not a requirement of tmf/pkg.
//
// The real-Postgres tests of the SQL templates are in the module pgtest, for the same reason.
//
// The kit owns no table and no queue of a service: the service calls it from its own
// transaction. See the reference example in PERSONAL_DATA.md.
package erasure
