# party-management release notes

Newest first. Images are tagged `party-management-vX.Y.Z`.

## Status transition guard on update and patch

`cmd.party.update` and `cmd.party.patch` no longer accept any status. `DeletionPending` and `Deleted` can be
neither set nor left through them (`CONFLICT`, 409 at the BFF). The accepted statuses follow TMF632: for an
individual `initialized`, `validated`, `deceased`; for an organization `initialized`, `validated`, `closed`
(the other type's final status is `INVALID_INPUT`, 422), plus the project's `Active`. The match is
case-insensitive and the status is stored and published capitalised (`Deceased`, `Closed`, ...), as before.
`Deceased` and `Closed` are not terminal. Any other value (for example `Suspended`) is 422. An unchanged or
omitted status still works. See ARCHITECTURE.md 3.1.

## GDPR erasure of a person (migrations 000017, 000018, 000019; chart 0.5.0)

Behaviour change and **irreversible data change**. See ARCHITECTURE.md section 8.

- `cmd.party.finalize_deletion` now **hard-erases** the person (every table, attachment bytes included,
  audit redacted, outbox scrubbed, ledger entry, confirmation `evt.privacy.customer.erased` through the
  outbox) instead of setting the status to `Deleted`. `cmd.party.purge` goes through the same erase and is
  idempotent.
- **The first start after the deploy irreversibly deletes every party that earlier releases soft-deleted**
  (status `Deleted`, persons and organisations): the start-up sweep hard-erases each one, with no undo. **Take a
  backup first** (restoring it is the only way back) and record the count beforehand with the SQL in
  docs/ERASURE_RUNBOOK.md section 8.2. The sweep runs on every start and on each replica; that is safe (a
  per-party advisory lock, a loser only confirms again) and finds nothing after the first start.
- A customer erasure erases the person too when it was the person's last customer (owner decision 2026-12-31, section 8.1 of the runbook; before this release it never did). An attachment of `ref_type` S3 is a
  pointer to an object in an external store: the erase queues the object (migration 000022, table
  `attachment_deletions`), a worker deletes it through the attachment storage port with retry and backoff, and the
  confirmation is held until the last object is deleted (runbook section 8.3, contract
  `docs/interfaces/external/attachment-storage.md`). No real adapter exists yet: unless `APP_ENV` is a development value (`dev`, `development`, `test`, `local`) the
  store refuses deletions (an unset `APP_ENV` counts as production, so the deployed staging and dev clusters get the refusing store; the erase stays pending and the 72 hour alert fires) unless
  `PARTY_MANAGEMENT_ATTACHMENT_STORE_ALLOW_MOCK=true`, which deletes nothing. Staging and dev gitops must set that env
  (`env.extra`) until a real adapter exists.
- A create or update of an erased person is refused with `CONFLICT`; `evt.customer.created` of an erased
  party is acked without a write.
- **New required configuration**: `ERASURE_REF_KEY` (same value in every service) unless `APP_ENV` is a
  development value; the pod does not start without it. Chart 0.5.0.
- **Migration 000018** rewrites party ids to the canonical form (lower case, hyphenated uuid) in every table,
  the outbox payloads and the audit copies, and stops with an error naming the number of pairs when two rows
  are one id in two forms (ARCHITECTURE.md section 9). Deploy it in a maintenance window after a backup;
  rolling back means restoring the backup (the down file does not restore the old forms). Migration 000017 and
  000019 are the kit's ledger and audit redaction (the down file of 000017 drops the ledger and is lossy).

## Bearer tokens no longer stored in outbox rows (migration 000015)

Security fix (GAP-012). Earlier versions copied the caller's `Authorization` header into
`outbox_events.headers`, so user JWTs sat at rest in the table until the row was cleaned up.

- **New rows** store the acting user only (`{"user": ...}`). The relay re-attaches `user` and ignores
  any stored `Authorization`.
- **Migration 000015** removes the `Authorization` key from every existing row (PENDING, FAILED and
  PUBLISHED alike) when the service starts. It is irreversible (the down migration is a no-op).
  Verify with: `SELECT count(*) FROM outbox_events WHERE headers ? 'Authorization' OR headers ? 'authorization';` (expect 0).
- **Backups and WAL archives** taken before the migration still contain the tokens. They expire with
  the tokens (short-lived access tokens); purge older backups if the retention is long.
- **Behaviour change**: `cmd.party.finalize_deletion` and `cmd.party.cancel_deletion` (sent by
  customer-management in reaction to `evt.party.deletion_initiated`) no longer need an
  `Authorization` header, because the event no longer carries one. All other commands still do.
  customer-management's party event consumer likewise no longer requires it.
- **Security note**: these two commands and the `evt.party.*` consumer are therefore protected by
  broker access control only: any publisher allowed to write to `tmf.party` (or `tmf.events`) can send
  them. See ARCHITECTURE.md, "Trust model of the saga commands".

## Attachment source and url rules (no migration)

Contract change (stricter input). See
[docs/interfaces/ATTACHMENTS.md](../../../docs/interfaces/ATTACHMENTS.md) for the shared contract.
Two inputs that were accepted before are now rejected on create and update of Individual and
Organization. Both fail the command with an `INVALID_INPUT` error, which the BFF returns as HTTP 422.

- **A new attachment with no source** (`ErrAttachmentSourceRequired`): an attachment with no `url`,
  no `content` and no `refId` is rejected. Before, it was stored as `Internal` with an empty `refId`.
- **A `url` on an already-stored attachment** (`ErrAttachmentURLOnStored`): an attachment that carries
  the `id` of a stored attachment and a non-empty `url` is rejected. Before, the `url` was silently
  ignored and the stored reference kept. To replace a reference, add a new attachment.

Definitions:

- An attachment is **new** when its `id` is empty or is not among the party's stored attachments.
  On create nothing is stored, so every attachment is new.
- A **`refId` counts as a source**: a new attachment with only a `refId` (no `url`, no `content`) is
  accepted.
- Echoed attachments (see "Echoed attachments on update" below) are skipped and never hit either rule.
- The existing url and reference format checks run first, so an invalid `url` is still reported as
  `ErrInvalidAttachmentURL`, also on a stored attachment.

There is no data migration: existing rows are untouched, including any stored with an empty `refId`.

## Attachment reference validation and ref_id length (migration 000014)

Contract change (security hardening of attachment links). See
[docs/interfaces/ATTACHMENTS.md](../../../docs/interfaces/ATTACHMENTS.md) for the shared contract.

### Rejected inputs (create and update of Individual and Organization)

Each attachment is validated before anything is persisted or published; a violation fails the
command with `ErrInvalidAttachmentURL` or `ErrInvalidAttachmentRef` (reported to the caller as an
invalid-input error):

- `url`: empty, or an absolute `http`/`https` URL with a host, at most 2048 characters, without
  whitespace or control characters. `javascript:`, `data:`, `vbscript:`, `mailto:`, relative values
  and an empty host (`https:///x`) are rejected.
- `refType`: empty (defaulted by the service), `Internal` or `S3`. Any other value is rejected.
- `refId`: at most 2048 characters, without whitespace or control characters. When it has a URI
  scheme it must be a safe `http(s)` URL or an `s3://bucket[/key]` reference (`refType: S3` with a
  `javascript:` refId is rejected). A bare object key or UUID has no scheme and passes.

### Migration 000014

`party_attachments.ref_id` is widened from `VARCHAR(255)` to `VARCHAR(2048)` so a stored url
(refType `S3` keeps the url in `ref_id`) fits the new cap. Widening a VARCHAR is metadata-only in
PostgreSQL: no table rewrite, no downtime. The down migration narrows it back to `VARCHAR(255)` (it fails if a longer
value is stored; shorten or delete those rows first).

### Echoed attachments on update

An update validates only new or changed attachments. An attachment that is byte-identical to a
stored one (same `id`, `name`, `mimeType`, `attachmentType`, `refType`, `refId`; no `url`, no
`content`) is an echo and is not validated again, so the UI edit form, which resends the stored
attachments, is not blocked by a legacy value (for example a `refId` with a space, or an unknown
`refType`, stored before these rules). Any difference, a missing `id` or an extra `url`/`content`
makes the attachment new or changed and it is validated in full. Existing legacy rows are not
rewritten by the migration.

## Attachment content ownership (migration 000013), first shipped in party-management-v0.7.0

Security fix: attachment bytes (`attachment_contents`) are now owned by a party
(`attachment_contents.party_id`, NOT NULL, foreign key to `parties` with `ON DELETE CASCADE`). A
client-supplied content id or `refId` can no longer read or overwrite another party's bytes.

### Data deleted by migration 000013 (action may be needed)

The migration backfills `party_id` from the attachment that owns the content, matching
`party_attachments.id = attachment_contents.id` for `Internal` attachments, then **deletes every
`attachment_contents` row it could not assign**. That removes:

- orphaned content that no attachment id owns (unreachable before, nothing is lost in practice);
- content that was reachable only through a live attachment's `ref_id` whose own `id` differs
  (for example an update that re-sent an Internal attachment without its id: the service generated
  a new attachment id and kept the old `refId`). **This is real data loss**: those attachments
  still exist, but their bytes are gone.

The migration cannot be amended (it has already run), and a new migration cannot restore deleted
rows. What to do:

- To find affected attachments: `SELECT id, owner_id, name FROM party_attachments WHERE ref_type = 'Internal' AND NOT EXISTS (SELECT 1 FROM attachment_contents c WHERE c.id::text = lower(ref_id));`
  (`lower(ref_id)` because `id::text` is lower-case and a client may have stored an upper-case UUID;
  it also lists Internal attachments that never had bytes: check them against the backup before
  restoring)
- Restore the bytes from a database backup taken before the upgrade, or ask the owners to
  re-upload the attachments.
- The service tolerates such attachments: reading the party returns the attachment without
  `contentData` (no error), and re-sending it keeps working.
- Rolling back (`000013 down`) drops the `party_id` column only; it does not bring the deleted
  rows back.

### Behaviour changes

- A client-supplied attachment id that another party already uses (as an attachment or as stored
  content) is silently replaced by a freshly generated id instead of being rejected, so the API
  no longer reveals whether a foreign id exists. A caller that races another writer for the same
  id gets a generic `invalid payload` error without the id.
- `DeleteParty` now locks the party row first. This fixes a deadlock (SQLSTATE 40P01, surfaced as
  a server error) when an update of a party raced its deletion.

### Known residual: existence oracle on client-chosen attachment and child ids

Replacing a taken attachment id silently (above) hides the id, but not that it was taken: a
caller who sends a client-chosen attachment id and gets a different id back learns that the id
is already in use by another party. Ids are random UUIDs, so this does not allow enumeration of
other parties' data; it is accepted. Callers must treat the returned attachment id, not the one
they sent, as authoritative. The same applies to the HTTP/message API: the attachment `id` in a
create or update response may differ from the request.

The six child tables (contact mediums, identifications, related parties, characteristics,
external references, tax exemptions) follow the same rule. A client-chosen child id that another
party already uses used to fail with SQLSTATE 23505, mapped to ALREADY_EXISTS and HTTP 409, which
told the caller the id exists. It is now regenerated silently, per table, before the rows are
written (the rows are then sorted by their final ids, so the lock order is unchanged); the party's
own ids are kept on update. The residual is the same as for attachments: a caller that sends an
id and gets a different one back learns it was taken, and must treat the returned id as
authoritative. A narrow race remains: if another party commits the same new id between the lookup
and the insert, the loser still gets 23505 (409), and only then.
