# Local dev token issuer

A dev/test-only OIDC issuer so smoke runs and e2e tests can call the BFF logged in, with any
role or scope, and no Auth0 credentials. Auth0 stays the only issuer outside local development.

**It signs tokens for anyone who can reach it. Never deploy it.**

## What it is

`services/self-service/bff/cmd/devissuer` (package `internal/devissuer`, built by
`services/self-service/bff/Dockerfile.devissuer`): a small Go service with an in-memory RSA key. It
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
- **Non-Kubernetes production has only `APP_ENV` as a guard.** Outside Kubernetes the only
  production marker the BFF can see is `APP_ENV=production|prod`; no other variable (for example
  `ENVIRONMENT`) and no `AUTH0_DOMAIN` value is checked. Any non-Kubernetes deployment (VM,
  bare docker, compose in a shared environment) must therefore set `APP_ENV=production`, and
  must never set `AUTH_ISSUER_MODE`.
  The compose `bff` service passes `APP_ENV` through from the host environment (or `.env`);
  an empty or unset value is not a production marker, so local dev behaviour is unchanged.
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

Services that read a token as themselves (Recommendation reads Product Inventory this way) default
`AUTH_TOKEN_URL` to the Auth0 tenant, and compose cannot set a variable by profile. Add
`-f docker-compose.yml -f docker-compose.dev-auth.yml` (or `COMPOSE_FILE=docker-compose.yml:docker-compose.dev-auth.yml`)
to the command so Recommendation uses `http://token-issuer:9000/token` (any client id, no secret).

The key lives in memory and the BFF caches the JWKS for 5 minutes: if you restart the issuer,
restart the BFF too.

`POST /token` is unauthenticated: every container on the compose network can mint a token for any
subject, role and scope. That is intended for the BFF (and the dev UI via the published port);
the `127.0.0.1:9000` publish is the only exposure to the host. Do not attach unrelated
containers to that network.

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

`POST /token` also accepts the OAuth2 client-credentials form a calling service sends the issuer
(`Content-Type: application/x-www-form-urlencoded`, `grant_type=client_credentials`, `client_id`, `scope`, `audience`):
the token's `sub` is the `client_id`, with no roles. The BFF uses it to read Order Management as itself
(`ORDER_MANAGEMENT_CLIENT_ID`, scope `order:read:any`, `order:cancel:any` to cancel a customer's own order and `order:create:any` to end a customer's own product) Product Inventory (`PRODUCT_INVENTORY_CLIENT_ID`, scope
`product:read:any`) and Appointment (`APPOINTMENT_CLIENT_ID`, scopes `appointment:read:any`, `appointment:create:any` and `appointment:update:any`); Recommendation reads Product Inventory the same way, and Billing and Invoicing reads Rating (`RATING_CLIENT_ID`, scope `charge:read:any`). Any client id is accepted and no secret is needed.

`POST /token` JSON body: `sub` (required), `email`, `customerId` (the customer id claim `https://tmf.rohekood.com/customer_id` that backend services scope a customer token by, `docs/architecture/API_AUTH.md`), `roles`, `scopes`, `audience`, `expires_in`
(seconds; negative mints an already expired token, useful for rejection tests). Role and scope
names are free-form; the role model (anonymous, customer, catalog_manager, customer_agent, admin)
and its scopes are defined by gap-010, which reads the roles claim above.

## In tests

Go tests can start `devissuer.New(...)` on an `httptest.Server` and `Mint` tokens directly (see
`bff/internal/auth/local_issuer_test.go`, which proves local tokens are accepted by
`NewLocalValidator`, and rejected for a bad signature, wrong audience, expiry, or by the Auth0
validator).

## UI login (dev-only role picker)

With the `dev-auth` profile, compose also starts `self-service-dev`: the SPA built with a dev-only
local login, on http://localhost:8088. Anonymous visitors who hit a protected route (or
"Log in") get a role picker (customer, catalog_manager, customer_agent, admin; "anonymous" is
simply not logged in). Picking a role does `POST /token` on the issuer for `dev|<role>` /
`<role>@dev.local`, keeps the token in `sessionStorage` (`dev-auth.session`) and uses it as the
Bearer for every API call and as the `access_token.<jwt>` websocket subprotocol. It is another
`AuthClient` (`ui/src/auth/LocalAuthProvider.tsx`), so the token gate and the 401 refresh/login
handling work unchanged; a forced refresh simply mints a new token for the same role. The
scopes sent per role are placeholders in `ui/src/auth/devAuth.ts` until gap-010 fixes the names.

The checkout cart is kept per browser user (see `useSessionCleanup`), but every dev login shares one
role-independent cart owner (`dev`), so switching role (customer -> admin) keeps the cart. The dev login
also keeps the cart when the browser has no `crypto.subtle` (the dev UI served over plain http on a
non-localhost host): real auth clears the cart there because it cannot verify the owner, the dev login
has no real users to protect.

```bash
export AUTH0_AUDIENCE=http://localhost/api
AUTH_ISSUER_MODE=local AUTH_ISSUER_URL=http://token-issuer:9000/ \
  docker compose --profile dev-auth up -d --build
# open http://localhost:8088
```

`DEV_UI_PORT`, `DEV_UI_ORIGIN` (the origin the browser uses, allowed by the issuer's CORS via
`ISSUER_CORS_ORIGINS`) and `DEV_AUTH_ISSUER_URL` (the issuer URL as the browser sees it,
default `http://localhost:9000`) adjust ports and hosts. `yarn dev` works too:
`VITE_DEV_LOCAL_AUTH=true yarn dev` (add `http://localhost:5173` to `ISSUER_CORS_ORIGINS`).

### Why it cannot reach production

- The switch is the **build-time** `VITE_DEV_LOCAL_AUTH=true` (`import.meta.env`, inlined in
  `auth/client.tsx`), not the runtime config: `config.js` / `window.__APP_CONFIG__` is editable
  in the browser and is never read for this.
- It is ignored in `MODE=production` (what `yarn build` and the default Dockerfile build use),
  so even a stray flag in a production build does nothing. The dev image uses
  `vite build --mode devauth` (Dockerfile build arg `DEV_LOCAL_AUTH`, set only by
  `self-service-dev`).
- With the flag off the login code is dead code and is removed from the bundle. Proof to repeat:
  `yarn build && grep -rE "Dev login|dev-auth|localhost:9000|Log in as" dist` finds nothing.
- The issuer only accepts browser calls from the origins in `ISSUER_CORS_ORIGINS` (exact
  match, never `*`), is published on 127.0.0.1 and is never in the Helm charts.
