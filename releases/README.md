# releases/

Helm charts for the TMF platform. The Flux CD GitOps manifests that deploy them are in the `tmf-gitops` repository.

## Directory Structure

```
releases/
├── charts/                          # Helm charts for all custom services
│   ├── tmf-platform/                # Umbrella chart for one-release app deployment
│   ├── bff/                         # Backend-for-Frontend (port 8080)
│   ├── billing-invoicing/           # Billing and Invoicing service (TMF678 bill run, REST API port 8080, bearer token; off by default in umbrella, needs Rating)
│   ├── customer-management/         # Customer Management service (port 8081)
│   ├── order-management/            # Order Management service (TMF622 product orders, REST API port 8080, bearer token; off by default in umbrella)
│   ├── geo-address/                 # Geographic Address service (REST API port 8080, RabbitMQ RPC; replaces mock-gis, off by default in umbrella)
│   ├── self-service/                     # Frontend SPA served by nginx (port 80)
│   ├── mock-billing/                # Test/staging stand-in Billing provider (no HTTP, off by default in umbrella)
│   ├── mock-gis/                    # Test/staging stand-in GIS provider (no HTTP, off by default in umbrella)
│   ├── party-management/            # Party Management service (port 8080)
│   ├── pocv/                        # POCV consumer service (no HTTP)
│   ├── pricing/                     # Pricing consumer service (no HTTP)
│   ├── credit-check/                # Credit Check RPC consumer service (HTTP: probes, exemptions admin API)
│   ├── service-catalog/             # Service Catalog Management service (REST API, port 8080)
│   ├── product-catalog-management/  # Product Catalog consumer service (no HTTP)
│   ├── qualification/               # Qualification consumer + Redis cache (no HTTP)
│   └── shopping-cart/               # Shopping Cart consumer service (no HTTP)
```

There is no `releases/flux/` in this repository: the Flux CD manifests (namespace, sources, infrastructure releases, one HelmRelease per app, the secrets example) live in the separate `tmf-gitops` repository, which deploys these charts from this repository's `GitRepository` source. Chart changes that need a manifest change (secrets, RabbitMQ topology, databases) are raised as items on the tmf-gitops board.

## Prerequisites

1. A running Kubernetes cluster with [Flux CD v2](https://fluxcd.io/docs/installation/) bootstrapped.
2. Helm 3 installed locally (for testing/dry-runs).
3. Container images built and pushed to `ghcr.io/rohekood/<service-name>`.
4. To run `scripts/check-helm-charts.sh`: `helm` and `python3` with PyYAML (`pip install pyyaml`);
   the script stops with a clear message when PyYAML is missing. `kubeconform` is optional.

## Quick Start with Flux

The Flux manifests are in the `tmf-gitops` repository, not here; follow its README to bootstrap Flux and
apply them. This repository contributes only the charts. On the Flux path, secrets are **per service**
(`party-management-secrets`, `customer-management-secrets`, `product-catalog-management-secrets`,
`qualification-secrets`, `shopping-cart-secrets`, `pocv-secrets`, `bff-secrets`, `self-service-secrets`), each with
its own `RABBITMQ_URL` and that service's own keys. Run `scripts/rabbitmq-setup-prod.sh` first to provision
the per-service broker users, then create the Secrets as described under "Runtime secrets" in the
`tmf-gitops` README. Do not create the single `tmf-secrets` Secret for Flux; it applies only to the direct
Helm / umbrella path below.

## Quick Start with Helm (single `tmf-secrets` Secret)

For a direct `helm install` of the charts (see the umbrella chart section below), one shared `tmf-secrets`
Secret holds every key. It is created by hand (or sealed/SOPS-encrypted) in the `tmf` namespace; never commit
one with real credentials:

```bash
kubectl -n tmf create secret generic tmf-secrets \
  --from-literal=RABBITMQ_URL='amqp://tmf:<password>@rabbitmq:5672/' \
  --from-literal=CUSTOMER_DB_URL='postgres://...'   # one key per row of the table below
```

> **Never commit a Secret with real credentials.** Use [Sealed Secrets](https://github.com/bitnami-labs/sealed-secrets), [SOPS](https://fluxcd.io/docs/guides/mozilla-sops/), or an external secrets operator.

## Deploy All Apps with One Helm Release (Umbrella Chart)

Use the `tmf-platform` umbrella chart to install all app charts with a single Helm release:

```bash
helm dependency update releases/charts/tmf-platform

helm upgrade --install tmf-platform releases/charts/tmf-platform \
  --namespace tmf \
  --create-namespace \
  --set bff.env.secretName=tmf-secrets \
  --set customer-management.env.secretName=tmf-secrets \
  --set party-management.env.secretName=tmf-secrets \
  --set pocv.env.secretName=tmf-secrets \
  --set product-catalog-management.env.secretName=tmf-secrets \
  --set qualification.env.secretName=tmf-secrets \
  --set shopping-cart.env.secretName=tmf-secrets
```

Disable any component at install/upgrade time:

```bash
helm upgrade --install tmf-platform releases/charts/tmf-platform \
  --namespace tmf \
  --set self-service.enabled=false
```

## Secret Keys Reference

For the Helm path, the `tmf-secrets` Secret must contain the following keys (the Flux path splits the same keys across per-service Secrets):

| Key | Used by |
|-----|---------|
| `CUSTOMER_DB_URL` | customer-management |
| `PARTY_DB_URL` | party-management |
| `CATALOG_DB_URL` | product-catalog-management |
| `CART_DB_URL` | shopping-cart |
| `QUALIFICATION_DB_URL` | qualification |
| `POCV_DB_URL` | pocv |
| `POSTGRES_PASSWORD` | postgres HelmRelease |
| `RABBITMQ_URL` | all backend services (uses `tmf` user) |
| `RABBITMQ_PASSWORD` | rabbitmq HelmRelease |

`POCV_DB_URL` must be a `postgres://user:pass@host:5432/db?sslmode=disable` URL: pocv applies its
schema with golang-migrate at startup and no longer accepts a `key=value` DSN (it fails with
`create migrator`). Check the live secret before rolling out a pocv image with the migrations.

## Database connection pool

Every Postgres-backed chart (customer-management, party-management, product-catalog-management,
qualification, shopping-cart, pocv) sets the `DB_MAX_OPEN_CONNS`, `DB_MAX_IDLE_CONNS`,
`DB_CONN_MAX_LIFETIME` and `DB_CONN_MAX_IDLE_TIME` environment variables from the `dbPool` values
(defaults `10`, `5`, `30m`, `5m`). The limits are per pod: Postgres sees `replicaCount x
maxOpenConns` connections from each service, so keep the total below `max_connections`. Keep
`maxOpenConns` at 2 or more: the outbox relay holds one connection for its publish transaction
(a lower value is ignored in favour of the default). `maxIdleConns` above `maxOpenConns` is lowered to `maxOpenConns`.

## Resources, HPA, PDB and NetworkPolicy

Each chart ships default resource requests and a memory limit, and opt-in (`enabled: false`)
`autoscaling`, `podDisruptionBudget` and `networkPolicy` values. See `docs/KUBERNETES.md` section 4
for the defaults, the RabbitMQ/Postgres isolation rules and the GitOps notes; `scripts/check-helm-charts.sh`
verifies them.

## Customer Engagement notification channel

`customer-engagement` sends notifications through the channel in `notificationChannel`: `log` (the default,
the mock channel that writes a redacted line to the log) or `smtp`. With `smtp` the render fails unless
`smtp.addr` (`host:port`) and `smtp.from` (a plain sender address) are set; `smtp.username` and `smtp.tls`
(`starttls` or `none`) are optional. The password is never a value: `smtp.passwordSecret.name` and `.key`
name an existing Secret and become a `secretKeyRef` for `SMTP_PASSWORD` (the Secret comes from GitOps). No
e-mail provider is chosen yet, so no provider values are set in the chart.

## Service account token

No service calls the Kubernetes API, so every chart sets `automountServiceAccountToken: false` on its
pod spec (value `automountServiceAccountToken`, default `false`). `scripts/check-helm-charts.sh` fails
when a chart mounts the token by default.

## Customising Values

Override Helm values in each service's HelmRelease (`spec.values`, in the `tmf-gitops` repository) or with `--set`, for example:

```yaml
spec:
  values:
    replicaCount: 2
    image:
      tag: "1.2.3"
    resources:
      requests:
        cpu: 100m
        memory: 128Mi
      limits:
        cpu: 500m
        memory: 256Mi
```

### Connection Parameters (RabbitMQ, Postgres, Redis/Valkey)

For sensitive values (URLs/passwords), use Kubernetes Secrets.
ConfigMap is not suitable for secrets.

Example for a backend service chart:

```yaml
env:
  secretName: tmf-secrets
  postgres:
    secretName: ""
    secretKey: CUSTOMER_DB_URL
  rabbitmq:
    secretName: ""
    secretKey: RABBITMQ_URL
```

Qualification chart also supports Redis/Valkey parameters:

```yaml
env:
  redis:
    addr: "valkey-master.tmf.svc.cluster.local:6379"
    secretName: ""
    addrSecretKey: ""
    passwordSecretKey: REDIS_PASSWORD
```

If `secretName` is empty under a connection block, the chart falls back to `env.secretName`.

## Local Dry-Run

```bash
helm template customer-management releases/charts/customer-management \
  --set env.secretName=tmf-secrets \
  --set image.tag=latest
```

## Order Decomposition (off by default)

`order-decomposition` (TMF622 to TMF641) consumes the completed product orders and their termination
requests, maps each order item to its service specifications with the rules of a local replica of the
service catalog and publishes the decomposed service order; it is a sub-chart of `tmf-platform` with
`order-decomposition.enabled=false`. It serves only the probes (`/healthz`, `/readyz`): no REST API, no
authentication, no Service, so there is no issuer setting and the chart must stay off every ingress,
route and gateway mapping. Enabling it needs `order-decomposition.env.serviceCatalogUrl` (the render
fails without it, and while `service-catalog.enabled=false` unless `serviceCatalogExternal=true`), the
`ORDER_DECOMPOSITION_DB_URL` and `RABBITMQ_URL` keys of `tmf-secrets`, the database
`tmf_order_decomposition_db` and the queues `q.order.decomposition` and `q.order.decomposition.catalog`
with their `.dlx` and `.dlq` (tmf-gitops). The service catalog's API is unauthenticated, so the call
carries no credentials. With `networkPolicy.enabled=true` set
`order-decomposition.networkPolicy.egress.serviceCatalog.enabled=true`, and with the service-catalog
policy on, `service-catalog.networkPolicy.ingress.orderDecompositionPods=true`; the umbrella refuses
a mismatch.

## Service Activation (off by default)

`service-activation` (TMF640 monitor, TMF653 service test) activates the RFS items of a service order
and publishes the result; it is a sub-chart of `tmf-platform` with `service-activation.enabled=false`.
Enabling it needs `service-activation.env.authIssuerUrl` and `authAudience` (the render fails without
them), the `SERVICE_ACTIVATION_DB_URL` and `RABBITMQ_URL` keys of `tmf-secrets`, the database
`tmf_service_activation_db` and the queue `q.service.activation` with its `.dlx` and `.dlq` (tmf-gitops).
The only network adapter is a mock NMS: a deployment configures nothing on a real network, and the
service does not refuse the mock in production. The REST API is read-only, operators only
(`serviceactivation:read:any`, `servicetest:read:any`) and has no in-cluster caller: keep it ClusterIP,
and list a caller under `networkPolicy.ingress.from` when the policy is on.

## Recommendation (off by default)

`recommendation` (TMF680 `queryProductRecommendation`) answers rule-based up-sell and cross-sell offers
for a customer; it is a sub-chart of `tmf-platform` with `recommendation.enabled=false`. It is
stateless and read-only: no database, no `ERASURE_REF_KEY`, no queue of its own. It asks the catalog
and the customer over RabbitMQ request-reply (`query.catalog.offering.list` and
`query.catalog.category.list` on `catalog_events`, `query.customer.get` on `customer.events`, answered
through the provisioned `catalog_rpc_queue` and `customer_rpc_queue`, replies by direct reply-to), so
the broker user needs write permission on those two exchanges and the right to consume with direct
reply-to (tmf-gitops), and it reads the customer's products from Product Inventory as itself with a
client-credentials token (scope `product:read:any`). Enabling it needs
`recommendation.env.authTokenUrl`, `authAudience`, `productInventory.url` and `productInventory.clientId`
(the render fails without them, and while `product-inventory.enabled=false` unless
`productInventory.external=true`), the `RABBITMQ_URL` and `RECOMMENDATION_CLIENT_SECRET` keys of
`tmf-secrets` and an Auth0 machine-to-machine application for it. With the product-inventory policy on,
set `product-inventory.networkPolicy.ingress.recommendationPods=true` (or admit it under `ingress.from`);
the umbrella refuses a mismatch. Its own REST API has no authentication yet
(`gap-025-recommendation-api-auth`) and no in-cluster caller: keep it ClusterIP, off every ingress,
route and gateway mapping, and list a caller under `networkPolicy.ingress.from` when the policy is on.

## Mock providers (test/staging only)

`mock-gis` and `mock-billing` answer the RPCs qualification (GIS) and the order saga (payment
authorize) need. There is no `mock-inventory` any more: `services/resource-allocation` answers both the
saga's inventory reserve/release (`gap-025-checkout-capacity-hold`) and qualification's capacity query
(`gap-025-resource-inventory-followups`) from its pools. Its chart (`resource-allocation`,
`gap-025-resource-allocation-chart`) is off by default in the umbrella, so a chart-deployed
qualification has no capacity responder until that chart is enabled. Each is its own
chart (one HelmRelease per chart, like every other service) and also a sub-chart of `tmf-platform`
gated by `<name>.enabled`, which defaults to `false` so production never ships them. Enable with
e.g. `--set mock-gis.enabled=true --set mock-billing.enabled=true`. `geo-address` (a real service with its own
database) answers the same GIS query and replaces `mock-gis`: never enable both (the umbrella refuses to render it).

- Images: `ghcr.io/rohekood/mock-gis` (built from `services/qualification/Dockerfile`
  with `CMD_PATH=./cmd/mock-gis/main.go`) and `mock-billing` (built
  from `services/pocv/Dockerfile` with `CMD_PATH=./cmd/mock-billing/main.go`), as in `docker-compose.yml`.
  CI publishes both from `.github/workflows/mock-providers-ci.yml` (reusing `_service-ci-template.yml` with its
  `build_args` input); tags follow `mock-gis-v<semver>` / `mock-billing-v<semver>` plus `latest`. GitOps overrides
  `image.tag` per release. Pull requests build both images without pushing (`push: false`), so a broken Dockerfile or
  `CMD_PATH` fails before merge.
- Releasing after a non-mock change: a release is cut only when a commit touches `services/*/cmd/mock-*/`
  (`semantic-release-monorepo` scopes to the service path). A change to `services/qualification/Dockerfile`,
  `services/pocv/Dockerfile`, their `go.mod`/`go.sum` or `pkg/**` runs the workflow but releases nothing, so the
  published image stays stale. To ship it, run the "Mock providers CI/CD" workflow on `main` with `workflow_dispatch`
  (Actions tab or `gh workflow run mock-providers-ci.yml --ref main`): it force-cuts a patch tag
  (`mock-gis-v<x.y.z+1>`, `mock-billing-v<x.y.z+1>`), builds and pushes both images, then bump `image.tag` in GitOps.
- Env: only `RABBITMQ_URL`, from `tmf-secrets` key `RABBITMQ_URL` like the other consumers.
- Restarts: the mocks fail fast on connection loss: they do not reconnect in-process, they exit 1
  (`mock-gis` after a 2s pause, so an outage does not spin) and rely on being
  restarted. A Deployment pod always uses `restartPolicy: Always`, so the kubelet restarts the
  container, and CrashLoopBackOff supplies the backoff that compose's restart policy lacks; there is
  no HTTP endpoint, so no liveness probe is configured.

### Payment answers: `account-payment` saga consumer or `mock-billing`, never both

The checkout saga's payment commands (`cmd.payment.transaction.authorize`, `cmd.payment.void`) are
answered by exactly one provider. `account-payment` answers them when `sagaPayment.enabled=true`
(the `account-payment` chart); `mock-billing` answers them when it is enabled. The two are mutually
exclusive: with both on, every command gets two answers (a decline can race an authorisation).
Switching over means disabling `mock-billing` and enabling `sagaPayment` in the same rollout.

`sagaPayment.enabled` also needs the cluster's broker topology first: queue `q.account.payment.saga`
and its `q.account.payment.saga.dlx` / `.dlq` dead-letter chain, bound to `ex.domain.order` with the
two command keys (`scripts/rabbitmq/definitions.json`). Roll the topology out before the flag. With
`RABBITMQ_PASSIVE_DECLARE=true` (a broker provisioned by GitOps) the consumer only checks that the
queue exists and fails to start without it; without it the consumer would declare the queue itself,
with its own arguments, which may not match the topology.
