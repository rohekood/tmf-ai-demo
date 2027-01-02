# Identity provider provider contract

Consumer: every service that adopted `pkg/apiauth` (`docs/architecture/API_AUTH.md`) and the BFF.
Versioned artefact: the Login Action `identity/auth0/actions/customer-id-claim.js` (tests:
`identity/auth0/actions/customer-id-claim.test.js`). Local stand-in: the dev-auth token issuer
(`services/self-service/docs/LOCAL_TOKEN_ISSUER.md`), which is a test double and never deployed.
Status: Auth0 is the production issuer; its tenant is operated outside this repository.

## 1. Purpose and caller

A customer's access token must say which customer it belongs to, so a service can scope the token to
that customer's own records (`apiauth.Principal.CustomerID`, a foreign record is a `404`). The claim is

| Claim | Value |
|---|---|
| `https://tmf.rohekood.com/customer_id` | the customer-management customer id (also the relatedParty id of the customer's orders and products), lowercase hyphenated uuid |

It is on the **access token** only, and present only for a user with a provisioned customer. A token
without it reaches no customer-scoped record (`403`).

## 2. Operations

### 2.1 Login Action `customer-id-claim` (Auth0 flow: Login / post-login)

Runs on every login. Reads `event.user.app_metadata` only and makes no network call.

| Input | Meaning |
|---|---|
| `app_metadata.customer_id` | the customer id, written by the platform backend (2.2) |
| `app_metadata.customer_erased` | any truthy value: the customer was erased (2.3) |
| `blocked` | a blocked user is refused by Auth0 before the Action; the Action also emits nothing for one |

The claim is set when `customer_id` is a uuid (any form `pkg/erasure.CanonicalCustomerID` accepts is
emitted in its canonical form) and `customer_erased` is not set. Otherwise nothing is set: a missing
value, a non-string, whitespace, a list, an `erased-<uuid>` tombstone, a value that is not a uuid.
**`user_metadata` is never read**: the user can edit it, so a claim taken from it would let any user
name another customer's id.

### 2.2 `app_metadata.customer_id` (written by the backend)

Only the backend writes it, with the Auth0 Management API, through the port in section 2.4, after
provisioning resolved or created the customer (`docs/plans/08_login_customer_provisioning.md`, `POST /api/v1/me/provision`). The value is
the customer id customer-management returned for the verified email. Applications and users have no
write path to `app_metadata`; the M2M application used for the write needs `update:users_app_metadata`
and, for the erasure lookup (2.3), `read:users`, nothing else, and its secret goes through gitops/SOPS like every
Secret (`docs/PRODUCTION_SECRETS.md`). The first token after provisioning has no claim; the next login
or refresh-token exchange carries it: Auth0 runs post-login Actions "after a user logs in and when a
Refresh Token is exchanged" ([About the Post Login Trigger](https://auth0.com/docs/customize/actions/explore-triggers/post-login),
checked 2026-12-31), so a refreshed access token is built by the Action again from the current
`app_metadata` (a later erasure or block therefore also drops the claim at the next refresh; an access
token already issued keeps it until it expires). The Action does not tell the two apart and does not need to.
Machine-to-machine (client-credentials) tokens never get the claim: they are issued by the separate
credentials-exchange trigger ([Client Credentials Exchange](https://auth0.com/docs/customize/actions/explore-triggers/credentials-exchange)),
which this Action is not bound to, so post-login does not run for them; and they have no user, so no
customer. Customer-scoped routes refuse a token without the claim (403); a service reaches other
customers' records only through an `:any` scope it was granted (`docs/architecture/API_AUTH.md`).

`POST /api/me/provision` of the BFF hands the customer id and the token subject (`sub`, the Auth0
user id) to the port after the customer is resolved or created, and answers without waiting: the write
runs in the background, is retried (5 attempts, 1 s doubling) and a failure is logged with the customer id
and never the email; it never fails the provision. A later call of the provision endpoint writes it again
(the write is idempotent). Writing a customer id also removes `customer_erased`, so a person who was
erased and signs up again is a new customer with a claim. Until a token carries the claim the BFF keeps
reading orders with its service credential and scopes the customer itself.

### 2.3 Erasure

When a customer is erased (`evt.customer.deleted`, `docs/architecture/PERSONAL_DATA.md`), the backend
removes `app_metadata.customer_id` and sets `app_metadata.customer_erased` (or deletes the Auth0
user). The BFF consumes `evt.customer.deleted` from its own queue (2.4), finds the users whose
`app_metadata.customer_id` is the erased id (Management API `GET /users`, Lucene query, `search_engine=v3`,
id in any accepted form is canonicalised first), and for each sets `customer_id` to null and
`customer_erased` to true (`PATCH /users/{id}`). No user found is a success (a customer may never have
logged in; a redelivery finds nothing). A failed call is retried by the consumer and dead-lettered when
the retries run out; a malformed event is dead-lettered at once. Two things hold even if that write lags: the Action never emits a tombstone id (not a uuid), and
an erased customer's records carry tombstone ids, so a token that still names the erased customer
reads nothing. The `customer_erased` flag is the Action's second guard, so a stale `customer_id` is
never emitted.

### 2.4 Port and adapters (BFF, `services/self-service/bff/internal/identity`)

| Method | Effect |
|---|---|
| `SetCustomerID(userID, customerID)` | `app_metadata.customer_id = customerID`, `customer_erased` removed |
| `ClearCustomerID(customerID)` | for every user naming it: `customer_id` removed, `customer_erased = true` |

Adapters, chosen by `IDENTITY_PROVIDER`:

| Value | Adapter |
|---|---|
| unset (default) | no sync: nothing is written, the consumer is not started |
| `auth0` | the Management API with the M2M client-credentials grant: `AUTH0_MGMT_CLIENT_ID`, `AUTH0_MGMT_CLIENT_SECRET` (gitops/SOPS), tenant `AUTH0_DOMAIN`, audience `https://<domain>/api/v2/`, scopes `update:users_app_metadata read:users` |
| `mock` | in memory, with the Login Action's rule applied to it (tests and the dev stack); refused unless `APP_ENV` is `dev`, `development`, `test` or `local` (an unset `APP_ENV` is production) or `IDENTITY_PROVIDER_ALLOW_MOCK=true` |

The erasure consumer is off until `IDENTITY_ERASURE_QUEUE` names a durable queue bound to
`evt.customer.deleted` on the `customer.events` exchange. The broker declares queues passively
(`RABBITMQ_PASSIVE_DECLARE`), so the queue, its dead-letter exchange and DLQ are provisioned in the
broker definitions first; setting the variable without the queue stops the BFF at start. Only `user_id`
is read from a search answer, and an error names the HTTP method and status, never a response body.

## 3. Idempotency

The Action is a pure function of the user's profile; a re-run gives the same claim.

## 4. Errors and mapping

The Action does not fail a login: with nothing valid to emit it emits nothing. A missing claim is `403`
at the service, never a login error.

## 5. Timeouts and retries

None for the Action (no network call). The Management API calls use a 10 s HTTP timeout; the write
after provisioning is retried by the BFF (2.2) and the erasure by its consumer (2.3).

## 6. Security

* The claim value comes from `app_metadata` (backend-writable only), never from `user_metadata`,
  never from a request.
* Every id is canonicalised, so an upper-case, braced or `urn:uuid:` form cannot differ from the
  record's customer id.
* The claim is on the access token, not the ID token (which a browser reads).
* The dev-auth issuer's `customerId` request field is the local stand-in, mint-anything by design.

## 7. Tenant configuration (operations, recorded not scripted)

Done by an Auth0 administrator; this repository does not script the tenant.

1. Actions > Library > Build custom > Trigger Login / Post Login, name `customer-id-claim`, paste
   `identity/auth0/actions/customer-id-claim.js`, Deploy.
2. Actions > Flows > Login: add the deployed Action to the flow.
3. Create the M2M application for the backend's Management API calls (2.2, 2.3), scopes
   `update:users_app_metadata` and `read:users`, and hand its secret to the BFF through gitops/SOPS.
4. Record the deployed Action version and date in the operations log. Redeploy on every change of the
   file (`node --test identity/auth0/actions` first).

## 8. Tests

`node --test identity/auth0/actions` (Node 20+, no dependencies; 100 % of the Action). The CI "Scripts" job runs it
with a 100 % coverage gate.
