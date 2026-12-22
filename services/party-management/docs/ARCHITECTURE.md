# Architecture: Asynchronous Party Management
00001| 
00002| ## Overview
...
[No changes to existing file, just verifying I can read it to ensure no overwrite errors]

## Attachment validation

Attachments on `cmd.party.create`, `cmd.party.update` and `cmd.party.patch` are validated by
`domain.ValidateAttachmentURL` and `domain.ValidateAttachmentRef` before persistence: `url` must
be empty or an absolute http(s) URL; `refType` must be empty, `Internal` or `S3`; `refId` is at
most 2048 characters (column `party_attachments.ref_id`, migration 000014), without whitespace or
control characters, and a schemed value must be a safe http(s) URL or an `s3://` reference. On
update, attachments identical to the stored ones are not re-validated. Details and rejected inputs:
[RELEASE_NOTES.md](RELEASE_NOTES.md) and [docs/interfaces/ATTACHMENTS.md](../../../docs/interfaces/ATTACHMENTS.md).
