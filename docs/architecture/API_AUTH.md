# Backend API authentication (`pkg/apiauth`)

How a backend service authenticates and authorizes its REST API. First adopter: Order Management
(`services/order-management/docs/ARCHITECTURE.md` s.2.2); second: Product Inventory
(`services/product-inventory/docs/ARCHITECTURE.md` s.2); third: Credit Check's admin API of the credit
exemptions (`services/credit-check/docs/ARCHITECTURE.md` s.2c); fourth: Appointment, the whole API including the technician admin API
(`services/appointment/docs/ARCHITECTURE.md` s.2); fifth: Customer Engagement's read APIs (`services/customer-engagement/docs/ARCHITECTURE.md` s.5.1); sixth: Billing and Invoicing's bill reads and bill run (`services/billing-invoicing/docs/ARCHITECTURE.md` s.5); seventh: Rating's charge read API (`services/rating/docs/ARCHITECTURE.md` s.4); eighth: Service Inventory's read API (`services/service-inventory/docs/ARCHITECTURE.md` s.2); ninth: Resource Inventory's read API (`services/resource-inventory/docs/ARCHITECTURE.md` s.2). The other services' API-auth tasks
(`gap-025-*-api-auth`, `gap-010-backend-scope-enforcement`) adopt the same package
and the same claim and scope conventions instead of writing their own.

## Mechanism

* **Token.** The access token the BFF validates: RS256 JWT from the platform's issuer (Auth0 in production; the dev-auth
  token issuer, `services/self-service/docs/LOCAL_TOKEN_ISSUER.md`, in local runs and tests only).
* **`apiauth.FromEnv(getEnv)`** builds the validator from `AUTH_ISSUER_URL` (the exact `iss`, trailing slash included) and
  `AUTH_AUDIENCE`, and returns an error when either is missing, so a service whose main calls it does not start unauthenticated.
  A plain-`http` issuer is refused when `KUBERNETES_SERVICE_HOST` is set or `APP_ENV` is `production`/`prod`.
  `CUSTOMER_ID_CLAIM_KEY` overrides the customer claim name.
* **`apiauth.Middleware(authenticator)`** answers `401` (`WWW-Authenticate: Bearer`, same body for every reason) for a
  missing or invalid token and otherwise puts an `apiauth.Principal{Subject, Scopes, CustomerID}` on the request context
  (`apiauth.PrincipalFrom`). Mount it in front of the router so unknown paths are covered too, and leave the probes outside it.
* The service decides what a scope allows. A handler that finds no principal sees an empty one, which has no scope: it fails closed.
* **Calling service:** `apiauth.ClientCredentials` is the OAuth2 client-credentials token source (cached, refreshed 30 s before
  expiry). The BFF uses it for Order Management (`order:read:any` to read, and a separate token of `order:cancel:any` to cancel the caller's own order after its own ownership check) Product Inventory (`product:read:any`) and Appointment (`appointment:read:any` and `appointment:create:any`, one token, after its own order-owner check); Recommendation
  uses it for Product Inventory, and Order Management for Product Inventory too (`product:read:any`, the ownership check of a product termination). The local issuer accepts the same form request (`grant_type=client_credentials`,
  `client_id`, `scope`, `audience`) and signs a token whose `sub` is the client id.
* **Tests:** `pkg/apiauth/apiauthtest` is an in-process issuer (discovery, JWKS, token endpoint) that mints tokens with any subject,
  scopes, permissions, customer, audience, expiry and a bad signature. Test-only: `pkg/rabbitmq/import_guard_test.go` fails the build of
  any non-test file that imports it.

## Conventions

| Item | Convention |
| --- | --- |
| Scope names | `<resource>:<verb>` for the customer's own records (`order:read`, `order:cancel`, `order:create`, `product:read`), `<resource>:<verb>:any` for an operator or service across customers |
| Customer claim | `https://tmf.rohekood.com/customer_id`, the customer-management customer id (the relatedParty id of the customer's orders and products), next to the email claim `https://tmf.rohekood.com/email` |
| Scopes in the token | the `scope` string and the Auth0 `permissions` array are merged |
| Admin scope | an operator-only API that no customer ever calls uses the single scope `<resource>:manage:any`, with no plain variant: `credit-exemption:manage:any` (list, grant and revoke the credit exemptions of any customer). Grant it to a named operator role in Auth0, never to a service credential; `manage` rather than `write` because it also reads, and `:any` because it reaches every customer |
| Own records only | a plain scope needs the customer claim and compares it with the record's customer; another customer's record is a `404` identical to an unknown id (no existence leak); a missing scope is `403` with `error="insufficient_scope"` |
| Audit user | the token's `sub`, never a request header |

## Operational notes

* **`order:create` / `order:create:any` (Order Management, `real-product-termination-order`).** `POST .../productOrder` ends products
  (`action: delete`). `order:create` plus the customer claim ends only the token's own products; `order:create:any` (operator) ends the
  products of one customer per order. Order Management checks ownership itself, reading each product from Product Inventory with its own
  `product:read:any` client credential, and answers a foreign product exactly like an unknown one (`404`).

* **Blast radius of the BFF's `order:read:any` and `order:cancel:any` credentials.** The BFF calls Order Management with client-credentials tokens that can
  read and cancel any order, so any BFF compromise reads and cancels every order. Use a dedicated M2M application whose only scopes are `order:read:any` and `order:cancel:any`,
  rotate its secret regularly and after any suspected leak, and restrict traffic to order-management with a network policy so only
  the BFF can reach it.
* **Blast radius of the BFF's `appointment:read:any` and `appointment:create:any` credential.** Appointment cannot check that an order named in a
  booking is the customer's, so the BFF does (the order must be the caller's, read from Order Management, before it searches, reads or books) and then calls as
  itself. A BFF compromise therefore reads every appointment and books for any customer and order. Use a dedicated M2M application whose only
  scopes are those two (never `appointment:update:any`, `workorder:*` or `technician:manage:any`), rotate its secret like the others, and restrict
  traffic to appointment with a network policy so only the BFF reaches it. The BFF refuses to start with `APPOINTMENT_URL` set and no `APPOINTMENT_CLIENT_ID`
  (`APPOINTMENT_CLIENT_SECRET` may be empty only for the dev issuer); a token failure answers the browser a generic `502`.
* **Blast radius of the `product:read:any` credentials.** The BFF's and Recommendation's credentials for Product Inventory can read
  any customer's products. Use one dedicated M2M application per calling service whose only scope is `product:read:any` (a leak of
  one is then revoked without touching the other), rotate the secrets like the Order Management one, and restrict traffic to
  product-inventory with a network policy so only those two services reach it.
* **The dev issuer is never deployed.** The `devissuer` image (`services/self-service/bff/Dockerfile.devissuer`, compose
  `token-issuer`) grants any scope to any `client_id` through a secretless `client_credentials` grant. It is for local dev-auth runs
  only and must never appear in a Helm chart; services refuse a plain-`http` issuer in Kubernetes or with `APP_ENV=production`.
* Compose gives the BFF and Order Management the same `AUTH0_AUDIENCE` default (`http://localhost/api`), so a default run validates
  one audience on both.

## Known limitations

* The identity provider does not emit the customer claim yet (`real-auth0-customer-id-claim`); the role model that grants scopes is
  `gap-010-jwt-roles-scopes-authorization`.
* The JWKS is cached for five minutes; there is no token revocation list (tokens are short-lived).
* Order Management, Product Inventory, Appointment, Assurance, Customer Engagement, Billing and Invoicing, Rating, Service Ordering, Service Inventory, Resource Inventory and Credit Check (its admin API only; the credit check itself is a broker command) have adopted it; the other services are open until their own tasks land.
* **Appointment's scopes and ownership.** Customer scopes `appointment:read` and `appointment:update` reach only the appointments whose `relatedParty` of role `customer` is the token's customer claim; `appointment:read:any`, `appointment:update:any` and `appointment:create:any` (booking, a calling service's) reach every record. Work orders need `workorder:read:any` and `workorder:update:any`, the technician admin API `technician:manage:any`. A foreign customer's appointment, one without a customer and an unknown id are all `404`; a list filtered on another customer's `relatedParty.id` is `403` and an empty filter value is `400`. The audit user is the token's subject (`sub`, or the client id of a service), never `X-User-ID`, which Appointment ignores.
* **Assurance's scopes.** Operators only, no customer variant (a trouble ticket has no customer ownership to match): `troubleticket:read:any` (list, get), `troubleticket:create:any` (open a ticket by hand), `troubleticket:update:any` (PATCH a status; resolving publishes `evt.troubleticket.resolved`, so grant it to named operators, never to a customer-facing credential). Every path but the probes needs a token (an unknown path is `401`); a missing scope is `403` before the id or body is read. The audit user is the token's `sub`, never `X-User-ID`, which Assurance ignores. No service calls the API today.
* **Service Ordering's scopes.** No customer variant (a service order is fulfilment's, with no customer ownership to match): `serviceorder:read:any` (list, get: operators only), `serviceorder:create:any` (POST serviceOrder), `serviceorder:update:any` (PATCH: start, complete, fail through the state machine; a PATCH to `cancelled` also needs `serviceorder:cancel:any`, checked once the body is read and before any change, so update alone cannot cancel) and `serviceorder:cancel:any` (POST cancelServiceOrder). The three write scopes are for the fulfilment service's identity and operators; reads are for operators alone (the fulfilment identity holds no read scope, so the idempotent repeat of a POST for an existing `externalId` answers `200` with the stored order only to a `serviceorder:read:any` holder and otherwise with `id`, `href`, `state` and `externalId` alone). Updating or cancelling an order releases its resources and publishes `evt.service.order.state.changed`, so grant them to named operators and the fulfilment client only, never to a customer-facing credential. Every path but the probes needs a token (an unknown path is `401`); a missing scope is `403` before the id or body is read. The audit user is the token's `sub` (the client id of a service), never `X-User-ID`, which Service Ordering ignores. Fulfilment itself flows over RabbitMQ (`cmd.service.order.create` and the resource and activation events carry no HTTP token), so no service calls the REST API today.
* **Customer Engagement's scopes and ownership.** Customer scopes `communication:read` (messages) and `loyalty:read` (loyalty accounts and the points ledger) reach only the records of the token's customer claim; `communication:read:any` and `loyalty:read:any` (operators, a calling service) reach every customer. A list filtered (`receiver.id`, `relatedParty.id`) on another customer is `403`, an empty filter value is `400`, and a customer may leave the filter out (it reads its own); another customer's record, and one without a customer, are `404` like an unknown id. An operator still names the customer. Every path but the probes needs a token; the scope is checked before the query or id is read. The API is read-only, so there is no audit user; `X-User-ID` is not read. No service calls the API today (`gap-025-customer-engagement-bff-ui` adds the BFF).
* **Billing and Invoicing's scopes and ownership.** Customer scope `bill:read` reaches only the bills and credit notes of the billing account whose id is the token's customer claim (Rating and Billing name the one account of a customer by the customer id); `bill:read:any` (operators, a calling service) reaches every account. The bill run needs `billrun:create:any` alone (operators and the future scheduler only; it makes bills and publishes `evt.bill.issued`, so never a customer-facing credential). A list filtered on another account's `billingAccount.id` is `403`, an empty filter value is `400`, a customer may leave the filter out (it reads its own); another account's bill or credit note by id is `404` like an unknown id. Every path but the probes needs a token; the scope is checked before the query, id or body is read. The audit user is the token's `sub`, never `X-User-ID`, which Billing ignores. No service calls the API today; Billing's own call to Rating's charge API carries a client-credentials token (see Rating's entry below).
* **Rating's scopes and ownership.** Customer scope `charge:read` reaches only the charges of the billing account whose id is the token's customer claim (`billingAccount.id` is the customer id); `charge:read:any` (operators, a calling service) reaches every account. A list filtered on another account's `billingAccount.id` is `403`, an empty filter value is `400`, a customer may leave the filter out (it reads its own); another account's charge by id is `404` like an unknown id. Every path but the probes needs a token; the scope is checked before the query or id is read. The API only reads, so there is no audit user to set; `X-User-ID` is ignored. **Billing and Invoicing reads Rating as itself**: its client-credentials token (`RATING_CLIENT_ID`/`RATING_CLIENT_SECRET`, scope `charge:read:any`, token endpoint `AUTH_TOKEN_URL`) lets it read the charges of every billing account, which a bill run needs. The blast radius is the charge read API only (amounts, offerings and order ids of every customer, nothing writable); issue the Auth0 machine-to-machine application with that one permission, never `bill:*` or `billrun:*`, and keep its secret to Billing. A token failure makes the bill run answer `502 chargesUnavailable` and bill nothing.
* **Service Inventory's scopes and ownership.** Customer scope `service:read` reaches only the services whose customer (`relatedParty` role `customer`) is the token's customer claim; `service:read:any` (operators, a calling service) reaches every customer. A list filtered on another customer's `relatedParty.id` is `403`, an empty filter value is `400`, a customer may leave the filter out (it reads its own); another customer's service by id, and one without a customer, are `404` like an unknown id. Every path but the probes needs a token; the scope is checked before the query or id is read. The API only reads, so there is no audit user; `X-User-ID` is ignored. No service calls the API today.
* **Resource Inventory's scopes.** Operators only, no customer variant (the inventory holds the network's ports, VLAN ids and ONTs, which belong to no customer): `resource:read:any` (list, get). Every path but the exact `GET /healthz`, `/readyz` and `/health` probes needs a token, an unknown path included (`401`); the scope is checked before the query string or the id is read (`403`, `WWW-Authenticate` names the scope). The API only reads, so there is no audit user; `X-User-ID` is ignored. No service calls the API today, so no client credential is needed.
* **The role that carries `credit-exemption:manage:any` is not defined yet** (`gap-010-jwt-roles-scopes-authorization` defines the role model): until then an Auth0 administrator grants the permission to the operators' role by hand. An exemption approves a customer without any credit scoring, so keep the role to the few people who may decide that, and review `audit.logged_actions` (`table_name = 'credit_exemptions'`, `user_name` is the operator) with the role.
* Gaps in `pkg/apiauth` itself (clock-skew and concurrency tests, the token source's mutex held during the token request) are
  tracked in `real-order-management-api-auth-followups`, not here.
