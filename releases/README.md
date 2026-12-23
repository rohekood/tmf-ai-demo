# releases/

Helm charts and Flux CD GitOps manifests for the TMF AI Demo platform.

## Directory Structure

```
releases/
├── charts/                          # Helm charts for all custom services
│   ├── tmf-platform/                # Umbrella chart for one-release app deployment
│   ├── bff/                         # Backend-for-Frontend (port 8080)
│   ├── customer-management/         # Customer Management service (port 8081)
│   ├── demo-ui/                     # Frontend SPA served by nginx (port 80)
│   ├── mock-billing/                # Demo stand-in Billing provider (no HTTP, off by default in umbrella)
│   ├── mock-gis/                    # Demo stand-in GIS provider (no HTTP, off by default in umbrella)
│   ├── mock-inventory/              # Demo stand-in Inventory provider (no HTTP, off by default in umbrella)
│   ├── party-management/            # Party Management service (port 8080)
│   ├── pocv/                        # POCV consumer service (no HTTP)
│   ├── product-catalog-management/  # Product Catalog consumer service (no HTTP)
│   ├── qualification/               # Qualification consumer + Redis cache (no HTTP)
│   └── shopping-cart/               # Shopping Cart consumer service (no HTTP)
└── flux/                            # Flux CD manifests
    ├── namespace.yaml               # tmf namespace
    ├── kustomization.yaml           # Root kustomization (apply this to bootstrap)
    ├── tmf-secrets.example.yaml     # Secret template — fill in real values, do not commit
    ├── sources/
    │   ├── gitrepository.yaml       # GitRepository: this repo (chart source)
    │   └── bitnami-helmrepository.yaml  # HelmRepository: bitnami (infra charts)
    ├── infrastructure/
    │   ├── postgres-release.yaml    # PostgreSQL HelmRelease (bitnami)
    │   ├── rabbitmq-release.yaml    # RabbitMQ HelmRelease (bitnami)
    │   └── redis-release.yaml       # Redis HelmRelease (bitnami, for qualification cache)
    └── apps/
        ├── bff.yaml
        ├── customer-management.yaml
        ├── demo-ui.yaml
        ├── party-management.yaml
        ├── pocv.yaml
        ├── product-catalog-management.yaml
        ├── qualification.yaml
        └── shopping-cart.yaml
```

## Prerequisites

1. A running Kubernetes cluster with [Flux CD v2](https://fluxcd.io/docs/installation/) bootstrapped.
2. Helm 3 installed locally (for testing/dry-runs).
3. Container images built and pushed to `ghcr.io/rohekood/<service-name>`.
4. To run `scripts/check-helm-charts.sh`: `helm` and `python3` with PyYAML (`pip install pyyaml`);
   the script stops with a clear message when PyYAML is missing. `kubeconform` is optional.

## Quick Start with Flux

### 1. Create the Secret

Copy and fill in `releases/flux/tmf-secrets.example.yaml`, then apply it:

```bash
cp releases/flux/tmf-secrets.example.yaml /tmp/tmf-secrets.yaml
# edit /tmp/tmf-secrets.yaml — set real passwords and connection strings
kubectl apply -f /tmp/tmf-secrets.yaml
```

> **Never commit a Secret with real credentials.** Use [Sealed Secrets](https://github.com/bitnami-labs/sealed-secrets), [SOPS](https://fluxcd.io/docs/guides/mozilla-sops/), or an external secrets operator.

### 2. Bootstrap Flux (if not already done)

```bash
flux bootstrap github \
  --owner=rohekood \
  --repository=tmf-ai-demo \
  --branch=main \
  --path=releases/flux
```

### 3. Apply the Kustomization manually (alternative)

```bash
kubectl apply -k releases/flux/
```

Flux will reconcile the `GitRepository`, install infrastructure (Postgres, RabbitMQ, Redis), then deploy all application services in dependency order.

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
  --set demo-ui.enabled=false
```

## Secret Keys Reference

The `tmf-secrets` Secret must contain the following keys:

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

## Customising Values

Override Helm values in each `releases/flux/apps/<service>.yaml` under `spec.values`, for example:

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

## Mock providers (demo/dev only)

`mock-gis`, `mock-inventory` and `mock-billing` answer the RPCs qualification (GIS and inventory
capacity) and the order saga (inventory reserve/release, payment authorize) need. Each is its own
chart (one HelmRelease per chart, like every other service) and also a sub-chart of `tmf-platform`
gated by `<name>.enabled`, which defaults to `false` so production never ships them. Enable with
e.g. `--set mock-gis.enabled=true --set mock-inventory.enabled=true --set mock-billing.enabled=true`.

- Images: `ghcr.io/rohekood/mock-gis`, `mock-inventory` (built from `services/qualification/Dockerfile`
  with `CMD_PATH=./cmd/mock-gis/main.go` / `./cmd/mock-inventory/main.go`) and `mock-billing` (built
  from `services/pocv/Dockerfile` with `CMD_PATH=./cmd/mock-billing/main.go`), as in `docker-compose.yml`.
  CI does not publish these images yet; they must be built and pushed before enabling the charts.
- Env: only `RABBITMQ_URL`, from `tmf-secrets` key `RABBITMQ_URL` like the other consumers.
- Restarts: the mocks fail fast on connection loss: they do not reconnect in-process, they exit 1
  (`mock-gis` and `mock-inventory` after a 2s pause, so an outage does not spin) and rely on being
  restarted. A Deployment pod always uses `restartPolicy: Always`, so the kubelet restarts the
  container, and CrashLoopBackOff supplies the backoff that compose's restart policy lacks; there is
  no HTTP endpoint, so no liveness probe is configured.
