# Attachment contract (party-management, product-catalog-management)

Attachments carry links that the demo UI renders, so both services validate them with the same
rules; the shared cases are in `testdata/attachment-url/cases.json` (also read by
`services/demo-ui/ui/src/lib/claims.test.ts`).

## Shapes

- Party (`cmd.party.create` and `cmd.party.update`, TMF632; patch and delete carry no attachments):
  `{ id, name, mimeType, attachmentType, refType, refId, url?, content? }`. Stored attachments are
  returned without `url` and `content` (and with `ownerId`, `createdAt`, `updatedAt`).
- Product offering (`cmd.catalog.offering.create` and `cmd.catalog.offering.update`; delete carries
  none): `{ id, name, description?, url, type }`.

## Rules

| Field | Rule |
|-------|------|
| `url` (both services) | empty, or an absolute `http`/`https` URL with a host; at most 2048 characters; no whitespace or control characters |
| party `refType` | empty (defaulted), `Internal` or `S3` |
| party `refId` | at most 2048 characters; no whitespace or control characters; a value with a URI scheme must be a safe http(s) URL or `s3://bucket[/key]`; a bare key or UUID passes |

Violations are rejected before anything is persisted or published (party: `ErrInvalidAttachmentURL`
/ `ErrInvalidAttachmentRef`; catalog: validation error, `INVALID_INPUT`, mapped to 422 by the demo-ui BFF).

The 2048 cap is aligned with `party_attachments.ref_id VARCHAR(2048)` (party migration 000014,
see `services/party-management/docs/RELEASE_NOTES.md`). Catalog stores attachments in JSONB, so
there is no column bound.

## Echoed attachments on update

Only new or changed attachments are validated on update. An attachment byte-identical to a stored
one (party: same `id`, `name`, `mimeType`, `attachmentType`, `refType`, `refId`, with no `url` or
`content`; catalog: every field equal) is not validated again, so editing an entity that holds a
legacy value (stored before these rules) works when the client resends it unchanged. Changing any
field of it, or sending it without its `id`, validates it in full. The catalog additionally
validates attachments only when the request carries `attachments` at all.
