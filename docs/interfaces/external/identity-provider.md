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

Only the backend writes it, with the Auth0 Management API, after provisioning resolved or created the
customer (`docs/plans/08_login_customer_provisioning.md`, `POST /api/v1/me/provision`). The value is
the customer id customer-management returned for the verified email. Applications and users have no
write path to `app_metadata`; the M2M application used for the write needs `update:users_app_metadata`
only (`read:users` if it reads first), nothing else, and its secret goes through gitops/SOPS like every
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
customers' records only through an `:any` scope it was granted (`docs/architecture/API_AUTH.md`). Until the write exists (follow-up
`real-auth0-customer-id-app-metadata-sync`) the BFF keeps reading orders with its service credential
and scopes the customer itself.

### 2.3 Erasure of the claim (the flag, a guard)

When a customer is erased (`evt.customer.deleted`, `docs/architecture/PERSONAL_DATA.md`) the backend
removes `app_metadata.customer_id` and sets `app_metadata.customer_erased` **only as a guard while
the user still exists** (the window before 2.4 has deleted it, or if a deletion is refused and waits
for an operator). Two things hold even if that write lags: the Action never emits a tombstone id (not
a uuid), and an erased customer's records carry tombstone ids, so a token that still names the erased
customer reads nothing. The `customer_erased` flag is the Action's second guard, so a stale
`customer_id` is never emitted. **Blocking the user is not an erasure** and is never the end state:
a blocked user keeps the e-mail and name (2.4).

### 2.4 Erase the user (`DeleteUser`, proposed port method; Auth0 Management API)

Depends on: owner decision 2026-12-28 (question 3 of `real-gdpr-erasure-contract`: a delete request to
every provider by default, retried and reported), `docs/architecture/PERSONAL_DATA.md` sections 3.14
and 4.11, and the common rules in [README.md](README.md) "Erasure at the provider". This is a
**port operation called by default** on every erasure, not an operator-only step. There is no Go port
for the identity provider today (the contract so far is a claim read by `pkg/apiauth`); the port to add
lives in customer-management, which owns the erasure and the customer's e-mail:

```go
FindUsers(ctx context.Context, customerID, verifiedEmail string) ([]string, error) // Auth0 user ids
DeleteUser(ctx context.Context, userID, idempotencyKey string) (DeleteUserResult, error)
```

**Deleted, not blocked (decision recorded on the task).** GDPR Art. 17 asks for erasure. A blocked
user still holds the e-mail, name and login history, so blocking does not erase; the owner's decision
of 2026-12-28 is to send a delete request to every provider. Blocking stays what 2.3 says: a guard
for the short window.

Sequence, in customer-management's erasure, **before** the delete transaction (the customer row and
its e-mail still exist) and outside it:

1. `FindUsers`: resolve the Auth0 users of the customer. First by
   `GET /api/v2/users?q=app_metadata.customer_id:"<canonical id>"&search_engine=v3` (scope `read:users`);
   when none is found and the platform has the verified e-mail, by `GET /api/v2/users-by-email`,
   keeping only users whose `app_metadata.customer_id` is empty or equal to the customer (so a user of
   another customer with the same e-mail is never deleted). A lookup that fails is transient: the
   erasure is not started, the request stays as it is today and is retried.
2. The delete transaction writes one provider erasure task per user id found (README rule 1), holding
   the Auth0 user id only. Zero users found writes no task and the `provider.identity` confirmation is
   `nothing_found`.
3. The worker calls `DELETE /api/v2/users/{id}` (scope `delete:users`). Auth0 answers `204`; a user
   that does not exist is `404`: `nothing_found`. The call is the Management API's own, so a
   deleted user's sessions and refresh tokens end with it; an **access token already issued stays
   valid until it expires** and carries a claim naming an erased customer, which the records no longer
   match (2.3 and `docs/architecture/API_AUTH.md`).

Request and answer (Management API reference,
[Delete a User](https://auth0.com/docs/api/management/v2/users/delete-users-by-id); written from the
reference as known, not fetched for this document: verify paths, scopes and status codes against the
tenant when the adapter is written):

| Call | Input | Success | `nothing_found` | Transient | Definite |
|---|---|---|---|---|---|
| search | `q` = `app_metadata.customer_id:"<id>"` | `200` with a list (may be empty) | an empty list | `429`, `5xx`, timeout | `401`, `403` |
| delete | path `{id}` | `204` | `404` | `429` (honour the rate-limit reset header), `5xx`, timeout | `401`, `403` (missing `delete:users`) |

* **Idempotent.** The same user id again is `404`: a success. No key is needed; the platform still
  records `erasure-<customerRef>-identity` on the task for its own log.
* **What the provider keeps.** The deleted user's profile, credentials and metadata go. **Tenant
  logs** that name the user id or e-mail (logins, failed logins, Management API calls) are kept by
  Auth0 for the retention of the tenant's plan and the platform cannot delete them: the outcome is
  `deleted`, and the retention is stated in the data processing agreement, not decided here. An
  upstream account of a social or enterprise connection (Google, a company directory) is not touched:
  only the tenant's user is deleted. Several users for one customer (two connections) are all deleted.
* **One user per customer.** The Login Action binds one user to one customer id (`app_metadata.customer_id`),
  so erasing that customer deletes that user. A person with another active customer reaches it by a new
  login and provisioning (`POST /api/v1/me/provision`); keeping two customers on one login is not part
  of the current model. Decision recorded on the task; a change of that model revisits it.
* **Credentials.** A separate Machine-to-Machine application with `read:users` and `delete:users`
  only, **not** the application of 2.2 (which has `update:users_app_metadata` only): a separate
  secret, through gitops/SOPS (`docs/PRODUCTION_SECRETS.md`); the tenant configuration (section 7)
  gains it. Two secrets mean a leaked write-path secret cannot delete users.
* **Rate limit.** The Management API is rate limited per tenant plan; a `429` is retried after the reset
  time the response gives; erasures are few, so the worker sends one request at a time.
* **Completion.** The last task publishes `evt.privacy.customer.erased` with `service: provider.identity`
  (README rule 5); until then the erasure is pending and the 72 hour alert applies.
* **Personal data crossing:** the customer id and the verified e-mail go in a search; only the Auth0
  user id goes in the task and the delete.
* **Test double:** the dev-auth issuer has no users to delete: a fake adapter answers `deleted` for an
  id it knows and `nothing_found` otherwise. A contract test against the tenant sandbox creates a user,
  deletes it, deletes it again (`nothing_found`), and searches by customer id (empty).

## 3. Idempotency

The Action is a pure function of the user's profile; a re-run gives the same claim. The user
deletion (2.4) is idempotent: a second delete is `404`, a success.

## 4. Errors and mapping

The Action does not fail a login: with nothing valid to emit it emits nothing. A missing claim is `403`
at the service, never a login error.

## 5. Timeouts and retries

The Action: none, no network call. The Management API write (2.2) is retried by its caller. The erasure
calls (2.4) run outside any request, with a 10 s deadline each, and are retried by the task worker
without a ceiling (README rule 3).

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
3. Create the M2M application for the backend's Management API write (2.2), scope
   `update:users_app_metadata`, and a second one for the erasure (2.4), scopes `read:users` and
   `delete:users`.
4. Record the deployed Action version and date in the operations log. Redeploy on every change of the
   file (`node --test identity/auth0/actions` first).

## 8. Not implemented yet

* `FindUsers` and `DeleteUser` (2.4), the provider erasure task and worker, the second M2M application, the
  `provider.identity` confirmation. Until they exist, an erased customer's Auth0 user stays in the tenant.
  The backend's `app_metadata` write (2.2) is itself open (`real-auth0-customer-id-app-metadata-sync`),
  so today the flag of 2.3 has nothing to set either.

## 9. Tests

`node --test identity/auth0/actions` (Node 20+, no dependencies; 100 % of the Action). The CI "Scripts" job runs it
with a 100 % coverage gate.
