# Attachment storage provider contract

Port: `AttachmentStore` at `services/party-management/internal/domain/attachment_store.go:22-27`
(`Delete(ctx, domain.AttachmentObject) error`). Adapters today: the mock
`services/party-management/internal/infrastructure/attachmentstore/attachmentstore.go:19` (`Mock`, logs the
type of the object and reports success) and the refusing store
`services/party-management/internal/infrastructure/attachmentstore/attachmentstore.go:30` (`Unconfigured`).
Status: mock is for test and staging only; no real adapter exists yet.

## 1. Purpose and caller

party-management stores an attachment with `ref_type` other than `Internal` (`S3`, in practice) as a
pointer only: a URL, an `s3://bucket/key` reference or a bare key. The bytes live in an object store
that is outside this repository (for example an S3 bucket holding the scan of a passport). When a
person is erased (GDPR Art. 17, `docs/architecture/PERSONAL_DATA.md` section 3.2), the erase removes the
rows of the person and queues each external object in the table `attachment_deletions`. A worker
(`AttachmentDeletionWorker`, polling every 30 seconds, on by default, no opt-in flag) calls
`Delete` for every queued object and, once the last object of a person is deleted, writes the
confirmation `evt.privacy.customer.erased` of party-management (`docs/interfaces/customer-erasure.json`).
Until then the erase is **not confirmed**, the completion ledger of Customer Management stays pending
and its 72 hour alert (`customer_erasures_overdue`) fires if the deletion does not succeed in time.
Owner decision 2026-12-28: an erasure sends a delete request to every external provider by default;
failures are retried and reported.

## 2. Operations

### 2.1 Delete

Deletes one object. **Idempotent**: deleting an object that does not exist (already deleted, never
uploaded, deleted by the provider's own lifecycle rule) is success.

Request (`domain.AttachmentObject`):

| Field | Type | Required | Meaning |
|---|---|---|---|
| RefType | string | yes | `ref_type` of the attachment row: `S3` (any non-`Internal` value is queued) |
| RefID | string | yes | the reference as stored: an `s3://bucket[/key]` URI, an http(s) URL or a bare object key; at most 2048 characters, no whitespace or control characters (`ValidateAttachmentRef`, `services/party-management/internal/domain/attachment_url.go:59`). A row with an empty reference is not queued (there is no object) |

Response: a nil error means the object is gone (or was never there). Any other error means "not
deleted, ask again".

## 3. Idempotency

The key is the object reference itself: deleting the same reference again returns success. The
worker may call `Delete` more than once for one object (a batch whose transaction does not commit is
run again, two replicas never take the same queue row at once but a crash between the call and the
commit repeats it), so an adapter must never fail a repeat.

## 4. Errors and mapping

| Provider outcome | Port result | Worker action |
|---|---|---|
| object deleted | nil | row marked deleted, its reference removed |
| object not found (404, `NoSuchKey`) | nil | same as deleted |
| bucket or key refused for a reason that will not change (403, malformed reference) | an error | retried like any other failure: there is no "definite" class, because dropping the request would leave personal data behind; the attempts keep being logged and the erase stays pending |
| 5xx, throttling (429, `SlowDown`), network error, timeout | an error | retried with backoff |
| no adapter configured (`domain.ErrAttachmentStoreNotConfigured`) | an error | retried with backoff |

An adapter's error text is logged (with the hash of the customer id and the queue row id, never the
reference): **an adapter must not put the reference, the bucket or a file name in its errors.**

## 5. Timeouts and retries

* Per call: 30 seconds, enforced by the worker through the context; the adapter must honour the
  cancellation.
* Retries: by the worker, for as long as the deletion fails, never dropped. First retry after 1 minute,
  then the wait doubles per failed attempt up to 1 hour (`attachmentBackoff`,
  `services/party-management/internal/infrastructure/postgres/attachment_deletions.go:33`).
* The attempts and the next try are in `attachment_deletions` (`attempts`, `next_attempt_at`);
  every failure logs a warning with `customerRef`, the queue row id and the attempt number.
* At the ceiling there is none: the request stays pending, visible as an erasure that is not complete
  in the completion ledger; after 72 hours the alert fires and the operator resolves the cause
  (`docs/ERASURE_RUNBOOK.md` section 8.3).

## 6. Authentication and authorization

Credentials of the real adapter come from configuration and the secret store
(`docs/PRODUCTION_SECRETS.md`), through environment variables that default to off: this repository
holds no credential and the mock needs none. The credential needs delete permission on the objects
of the bucket(s) that hold attachments (for S3 `s3:DeleteObject`, and `s3:DeleteObjectVersion` when
the bucket is versioned: see section 9) and nothing else. Rotation: by the secret store; the adapter
reads the credential per client, not once at start.

Selection today: the mock runs only when `APP_ENV` is a development value (`dev`, `development`, `test`, `local`) or
`PARTY_MANAGEMENT_ATTACHMENT_STORE_ALLOW_MOCK=true`; an unset `APP_ENV`, `prod`, `production` or `staging` runs the
refusing store (unset means production).

## 7. Service levels and limits

One delete request per object, at most 20 objects per batch, one batch every 30 seconds per replica
(replicas take disjoint rows with `FOR UPDATE SKIP LOCKED`). The provider's rate limit response
(429 or `SlowDown`) is an error and is retried with backoff. Availability: the erasure is due within the
period the owner sets for the ledger (72 hours to alert), so the provider must be available enough
to delete within it.

## 8. Versioning

Additive: a new optional field of `AttachmentObject` is ignored by an adapter that does not know it.
A change of the meaning of `Delete` (for example a soft delete) is a new method and a new version of
this document, with notice to the provider team.

## 9. Personal data

The reference can embed a file name and identifies a document of a person (a passport scan), so it is
personal data. It crosses the boundary in the delete request only. In the platform it is kept in
`attachment_deletions.ref_id` from the erase until the provider has deleted the object, and is
nulled in the same statement; the row is removed when the erase is confirmed. The queue is not
audited (its audit copy would keep the reference it exists to delete), and the reference is never
logged.

What the provider **must not keep**: the object, all of its versions and delete markers
(a versioned bucket needs a lifecycle rule or a version-aware delete so that "deleted" means
unrecoverable), replicas, and any backup or access log line longer than the provider's stated
retention. What the provider may keep: a deletion audit entry (key hash or key, time), for the
period it states in the data processing agreement.

## 10. Test double and contract test

The mock (`Mock`) logs `refType` only and reports success: it deletes nothing. It is refused in
production by default so that an erasure is never confirmed on its word. The fake store of
`services/party-management/internal/infrastructure/postgres/attachment_deletions_test.go` drives the
success, failure, retry and partial-batch paths.

A real adapter must pass, against the mock and in staging against the provider's sandbox:

1. `Delete` of an existing object returns nil and the object can no longer be read.
2. `Delete` of the same reference again returns nil.
3. `Delete` of a reference that never existed returns nil.
4. A provider failure (5xx, throttling, timeout, cancelled context) returns an error that holds no
   reference.
5. A context cancelled during the call returns before the provider answers.

## 11. Not implemented by the current mock

* Everything in section 2: the mock deletes no object. A real adapter for the object store
  (credentials, bucket names, region, version handling) is not built; it is selected by a new value of
  the adapter setting, off by default, and lands as its own task.
* Reporting a failure by metric: a failure is a warning in the log and the pending erasure in the
  completion ledger; there is no per-object gauge.
* Bucket selection from the reference: the mock ignores the bucket.
