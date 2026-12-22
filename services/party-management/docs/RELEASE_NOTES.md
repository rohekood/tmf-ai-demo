# party-management release notes

Newest first. Images are tagged `party-management-vX.Y.Z`.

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
