# Production Secrets

This document describes the per-service credentials to inject for production deployments.
Local development uses `guest:guest` for all services (see `docker-compose.yml`).

## RabbitMQ

Each service reads a single `RABBITMQ_URL` environment variable.
In production, inject a K8s Secret per service containing the service-specific URL.

Run `scripts/rabbitmq-setup-prod.sh` once against the production broker to create the users.

Actual passwords are NOT stored in this repo. Store them in your secrets manager
(Vault, AWS Secrets Manager, GCP Secret Manager, etc.) and reference them in K8s Secrets.
See `.env.production.example` for the variable names expected per service.

### Per-service RabbitMQ usernames

| Service | RabbitMQ user |
|---|---|
| party-management | `tmf_party` |
| customer-management | `tmf_customer` |
| product-catalog-management | `tmf_catalog` |
| qualification | `tmf_qualification` |
| shopping-cart | `tmf_cart` |
| pocv | `tmf_pocv` |
| bff | `tmf_bff` |

### K8s Secret example (party-management)

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: party-management-secrets
type: Opaque
stringData:
  RABBITMQ_URL: "amqp://tmf_party:<password>@rabbitmq:5672/tmf"
```

Reference it in the Deployment:

```yaml
envFrom:
  - secretRef:
      name: party-management-secrets
```

## GDPR erasure keys and journal credentials

The shared erasure kit (`pkg/erasure`, `docs/architecture/PERSONAL_DATA.md` sections 4.5, 4.11 and
4.13) reads two secrets and, in customer-management and the replay command, the credentials of the
erasure journal bucket. **The kit fails closed. A service that consumes
`evt.customer.deleted` refuses to start when `ERASURE_REF_KEY` is unset (`erasure.LoadConsumerKeys`);
customer-management and the replay command, which also write and read the journal, refuse to start
when `ERASURE_LEDGER_KEY` is unset too (`erasure.LoadKeys`), unless `APP_ENV` is one of `dev`,
`development`, `test` or `local` (case-insensitive, trimmed).** With `APP_ENV` unset or any other value
(`production`, `prod`, `staging`, a typo) real keys are required. Only under an allowlisted `APP_ENV`
does a missing key fall back to a public development key, and the loader then logs a warning with
`log/slog` that names the variables (`erasure: using the public development key(s)`; never the key).
A deployment that forgets `APP_ENV` therefore does not start instead of running on public keys:
set `APP_ENV` explicitly, in a chart's values for every environment, and set it to an allowlisted
value only where the dev keys are wanted (a local compose run: `APP_ENV=local`; `docker-compose.yml`
passes `${APP_ENV:-}`, which is empty and so needs the variable set or the real keys given). Staging
and shared environments use real keys. `ERASURE_REF_KEY` must differ from `ERASURE_LEDGER_KEY` and from
every key in `ERASURE_LEDGER_KEYS_PREVIOUS`: `LoadKeys` refuses equal keys. A key that is set but not hex,
or shorter than 32 bytes, is refused everywhere.

| Variable | Who needs it | Meaning |
|---|---|---|
| `ERASURE_REF_KEY` | **every service that consumes `evt.customer.deleted`**, customer-management and the replay command | Key of `customer_ref = hex(HMAC-SHA-256(customer id, key))`, the value the tombstone ledger, the confirmation event and the journal hold instead of the id. **The same value in every service**: customer-management matches the confirmations' `customerRef` against its own. Hex, at least 32 bytes: `openssl rand -hex 32`. |
| `ERASURE_LEDGER_KEY` | customer-management and the replay command only | Current key of the erasure journal: encrypts the customer id of each request entry and signs request and void entries. Hex, at least 32 bytes. Held in the secret store, with an **offline escrow copy kept apart from the backups**. Never in the database or the bucket. |
| `ERASURE_LEDGER_KEY_VERSION` | same | Name of the current ledger key, recorded in every entry as `key_version` (default `1`; letters, digits, `.`, `-`, `_`, at most 32). |
| `ERASURE_LEDGER_KEYS_PREVIOUS` | same | Older keys that must still read entries: comma-separated `version=hexkey`. Rotation (yearly and on suspicion): put the new key in `ERASURE_LEDGER_KEY` with a new version and move the old one here; keep a version until the last entry written under it leaves the retention. An object whose `key_version` is not listed is ignored by replay and alerted. |

Journal bucket (`pkg/erasure/s3journal`): a versioned bucket with object lock, next to the off-host
backups, one object per entry.

| Variable | Meaning |
|---|---|
| `ERASURE_JOURNAL_ENDPOINT`, `ERASURE_JOURNAL_BUCKET`, `ERASURE_JOURNAL_REGION` | S3 API host:port, bucket, optional region |
| `ERASURE_JOURNAL_ACCESS_KEY`, `ERASURE_JOURNAL_SECRET_KEY` | **Two different credentials.** customer-management: append only (create objects under `requests/` and `voids/`, no read, overwrite or delete). The replay command: read only (list **object versions** and read, write nothing: `s3:ListBucketVersions` and `s3:GetObject`), short-lived, issued per restore and revoked afterwards. The replay lists versions and **fails on a delete marker** under `requests/` or `voids/` (object lock does not stop `DeleteObject` from adding one, and a marker hides an entry): investigate who deleted it and remove the marker as the bucket's administrator, then run the replay again. |
| `ERASURE_JOURNAL_INSECURE` | `true` for plain HTTP; never in production |
| `ERASURE_JOURNAL_RETENTION_DAYS` | optional per-object compliance lock set by the writer; leave unset and use the bucket's default retention (at least the backup retention plus 30 days and never under 90) so the append-only credential needs no retention permission |

Customer-management only, not secrets (set in the chart's values or the environment):

| Variable | Meaning |
|---|---|
| `APP_ENV` | `production` (or `staging`) in a real deployment. The dev keys are used only for `dev`, `development`, `test` or `local`. |
| `ERASURE_EXPECTED_SERVICES` | **Required**, comma-separated: the services whose `evt.privacy.customer.erased` confirmation completes an erasure request (the `service` field of their confirmations, for example `account-payment,quote`). Empty or unset: the service does not start. Every consumer of `evt.customer.deleted` must be listed (PERSONAL_DATA.md section 5). |
| `ERASURE_RETRY_INTERVAL` | optional Go duration, default `30s`: how often the retry worker finishes requests whose journal append or delete is still pending. |
| `ERASURE_LEDGER_RETENTION` | customer-management only, optional Go duration: how long a `completed` or `voided` request of the completion ledger is kept (PERSONAL_DATA.md 4.5 item 4: at least the backup retention plus 30 days, **never under 90 days**: a value under `2160h` stops the service). Unset, or an explicit `0` (the same thing, not refused): nothing is pruned and a warning is logged. |

K8s Secret example (customer-management; the other consumers get only `ERASURE_REF_KEY`):

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: customer-management-erasure
type: Opaque
stringData:
  ERASURE_REF_KEY: "<64 hex characters>"
  ERASURE_LEDGER_KEY: "<64 hex characters>"
  ERASURE_LEDGER_KEY_VERSION: "1"
  ERASURE_JOURNAL_ENDPOINT: "s3.backup.internal:443"
  ERASURE_JOURNAL_BUCKET: "tmf-erasure-journal"
  ERASURE_JOURNAL_ACCESS_KEY: "<append-only access key>"
  ERASURE_JOURNAL_SECRET_KEY: "<append-only secret key>"
```

If `ERASURE_LEDGER_KEY` is lost, entries can no longer be decrypted or verified: treat it as an
incident (`PERSONAL_DATA.md` 4.11 item 5).

## Geographic Address id key

`GEO_ADDRESS_ID_KEY` (geo-address, at least 16 bytes) is the secret the sealed address ids of the
service's first version were issued under. It only opens those legacy ids (they are registered on
first read); new ids are random and need no key. The chart policy still **requires** it: the
`tmf-platform` umbrella refuses to render `geo-address.enabled=true` while
`geo-address.env.idKey.secretKey` is empty (`geo-address.env.idKey.secretName` when it is not in
`env.secretName`), the Deployment reads it with a `secretKeyRef` and never as a literal, and every
replica reads the same value. Generate it with `openssl rand -base64 32`. Never use the public
compose development value (`docker-compose.yml`). Like every production Secret, it is provisioned
SOPS-encrypted in the GitOps repository (`rainoko/enercon-gitops`); this repository holds no value.

| Key | Who needs it | Meaning |
|---|---|---|
| `GEO_ADDRESS_ID_KEY` | every geo-address replica | Opens legacy sealed address ids. Same value in all replicas; losing it makes those ids unknown (404), nothing else. |

The service itself starts without the key (the ids are then unknown): unlike the erasure kit it does
not fail closed on `APP_ENV`, because the key protects no live data and the codec is to be retired
(task `gap-025-geo-address-legacy-id-retire`). The render-time requirement is the enforcement.
