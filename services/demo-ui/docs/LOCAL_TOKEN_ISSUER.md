# Local dev token issuer

A dev/test-only OIDC issuer so smoke runs and e2e tests can call the BFF logged in, with any
role or scope, and no Auth0 credentials. Auth0 stays the only issuer outside local development.

**It signs tokens for anyone who can reach it. Never deploy it.**

## What it is

`services/demo-ui/bff/cmd/devissuer` (package `internal/devissuer`, built by
`services/demo-ui/bff/Dockerfile.devissuer`): a small Go service with an in-memory RSA key. It
serves OIDC discovery, a JWKS, and a token endpoint. Tokens are RS256 JWTs shaped like the Auth0
access tokens the BFF validates in production:

| Claim | Value |
| --- | --- |
| `iss` | `ISSUER_URL` (exact string, trailing slash included) |
| `aud` | `[ISSUER_AUDIENCE]` (the BFF's `AUTH0_AUDIENCE`) unless the request overrides it |
| `sub`, `iat`, `exp` | from the request (`exp` default 1 h, max 24 h) |
| `scope` | requested scopes, space separated |
| `permissions` | requested scopes as an array (Auth0 RBAC shape) |
| `https://tmf.rohekood.com/roles` | requested roles (array; key from `ROLES_CLAIM_KEY`) |
| `https://tmf.rohekood.com/email` | requested email (key from `EMAIL_CLAIM_KEY`), when given |

The BFF validates it through the same path as Auth0 (`jwks.CachingProvider` discovery, RS256,
issuer, audience, clock skew); only the issuer URL differs.

## Safety model

- The BFF trusts the local issuer only when `AUTH_ISSUER_MODE=local` and `AUTH_ISSUER_URL` is set.
  The default (unset or `auth0`) trusts only `https://$AUTH0_DOMAIN/`.
- `config.Validate()` makes the BFF refuse to start with `AUTH_ISSUER_MODE=local` when
  `KUBERNETES_SERVICE_HOST` is set (every pod) or `APP_ENV` is `production`/`prod`.
- The Helm charts never set these variables; `TestHelmChartsNeverEnableLocalIssuer`
  (`bff/internal/config`) fails if any file under `releases/charts/` mentions them.
- The issuer is a docker compose service in the `dev-auth` profile only, published on
  `127.0.0.1:9000`, and built from its own Dockerfile, not the production BFF image.

## Run it

```bash
export AUTH0_AUDIENCE=http://localhost/api
AUTH_ISSUER_MODE=local AUTH_ISSUER_URL=http://token-issuer:9000/ \
  docker compose --profile dev-auth up -d --build
```

The key lives in memory and the BFF caches the JWKS for 5 minutes: if you restart the issuer,
restart the BFF too.

## Get a token per role

```bash
mint() { # mint SUB EMAIL "role1 role2" "scope1 scope2"
  jq -n --arg sub "$1" --arg email "$2" --arg roles "$3" --arg scopes "$4" \
    '{sub:$sub, email:$email, roles:($roles|split(" ")), scopes:($scopes|split(" "))}' |
  curl -fsS -X POST localhost:9000/token -H 'Content-Type: application/json' -d @- | jq -r .access_token
}
TOKEN=$(mint "auth0|admin-1" admin@example.com "admin" "read:customers write:customers")
curl -H "Authorization: Bearer $TOKEN" localhost:8080/api/customers
```

`POST /token` body: `sub` (required), `email`, `roles`, `scopes`, `audience`, `expires_in`
(seconds; negative mints an already expired token, useful for rejection tests). Role and scope
names are free-form; the role model (anonymous, customer, catalog_manager, customer_agent, admin)
and its scopes are defined by gap-010, which reads the roles claim above.

## In tests

Go tests can start `devissuer.New(...)` on an `httptest.Server` and `Mint` tokens directly (see
`bff/internal/auth/local_issuer_test.go`, which proves local tokens are accepted by
`NewLocalValidator`, and rejected for a bad signature, wrong audience, expiry, or by the Auth0
validator).

## UI login

The SPA still logs in through Auth0. Until the follow-up task `dev-local-token-issuer-ui-login`
lands, use the token-injection path: mint a token as above and call the BFF directly, or seed the
Auth0 localStorage cache for UI-only pages (note that cache stub does not work for BFF calls).
