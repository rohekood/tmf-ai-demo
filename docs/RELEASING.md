# Releasing

Every service with a CI workflow in `.github/workflows/` is released by semantic-release on each push to `main`
that touches `services/<name>/**` or `pkg/**`. A release creates the git tag `<name>-v<semver>`, a GitHub
release, and the container images that Kubernetes pulls.

| Service | Workflow | Tag | Images (ghcr.io/rohekood/...) |
|---|---|---|---|
| self-service | `self-service-ci.yml` | `self-service-v<semver>` | `self-service:<tag>-bff`, `self-service:<tag>-ui` (also `latest-bff`, `latest-ui`) |
| account-payment, agreement, appointment, assurance, billing-invoicing, credit-check, customer-engagement, customer-management, geo-address, order-decomposition, order-management, party-management, pocv, pricing, product-catalog-management, product-configurator, product-inventory, promotion, qualification, quote, rating, recommendation, resource-allocation, resource-inventory, service-activation, service-catalog, service-inventory, service-ordering, shopping-cart | `<name>-ci.yml` through `_service-ci-template.yml` | `<name>-v<semver>` | `<name>:<tag>` (also `latest`) |
| mock-providers (`mock-providers-ci.yml`) | two template jobs, `mock-gis` and `mock-billing` | `mock-gis-v<semver>`, `mock-billing-v<semver>` (no `mock-providers-v*` tag) | `mock-gis:<tag>`, `mock-billing:<tag>` (also `latest`) |

Every Go service under `services/` has a workflow (the table above covers all 31 `*-ci.yml` files; self-service is the only
non-template one, and `mock-providers-ci.yml` is one file that builds two images). A new service needs its own `<name>-ci.yml`, copied from `shopping-cart-ci.yml` with the name
replaced (path filter `services/<name>/**` and `pkg/**`, `docker_context_path: .` because each Dockerfile copies
`pkg/`); until it exists its chart cannot pull a published image. Images go only to `ghcr.io/rohekood/`, the one
registry the cluster image allow-list accepts. Tests are not in these workflows: `ci.yml` plans and runs them for
every module.

## What triggers a release

Squash merges use the PR title, and the harness titles PRs in plain English (`Payment method tokenization end
to end (#800)`), not `feat:`/`fix:`. The default semantic-release analyzer ignores such commits, so for months
no workflow cut a release or built an image. The shared config in `.github/semantic-release/base.json` therefore
sets `releaseRules` for `@semantic-release/commit-analyzer`:

| Commit | Release |
|---|---|
| a `BREAKING CHANGE` note or `!` | major |
| `feat:` / `feat(scope):` | minor |
| anything else (plain titles, `fix:`, `chore:`, ...) | patch |

Both `self-service-ci.yml` and `_service-ci-template.yml` build `.releaserc.json` from that one file with `jq`,
adding only the tag format (and `semantic-release-monorepo` for the template). The monorepo plugin counts only
commits that touch the service directory; self-service counts every commit and relies on the workflow path filter
(`services/self-service/**`, `pkg/**`), so a `pkg/` change also releases self-service. A `pkg/`-only change does
not release the monorepo services (the plugin filters by the service directory).

A merge to `main` that touches a service's paths therefore always produces a patch release at least. Do not
put `BREAKING CHANGE` in a commit body unless a major bump is intended.

## Forcing a release

Run the service's workflow from the Actions tab (`workflow_dispatch`) on `main`:

- Template services: always cut a patch release of the selected commit (reusing the tag if HEAD is already tagged).
- self-service: tick `force_release`; without it the run just repeats semantic-release.

The tag is pushed without a GitHub release object, and the images are built from that commit.

## Checking a config locally

```sh
git clone <repo> scratch && cd scratch
jq '. + {tagFormat: "self-service-v${version}"}' .github/semantic-release/base.json > .releaserc.json
npx -p semantic-release@24 semantic-release --dry-run --no-ci
```

The dry run needs a git `origin` URL; delete the `github` plugin from `.releaserc.json` to avoid needing a token.
Never push tags from a scratch clone.

## Linting the workflows locally

CI's `actionlint` job lints every file in `.github/workflows/`. Run the same check before pushing a workflow
change; nothing needs installing (Go downloads and runs the pinned version):

```sh
go run github.com/rhysd/actionlint/cmd/actionlint@v1.7.12 -color
```

Keep the version equal to `ACTIONLINT_VERSION` in `.github/workflows/ci.yml`; bump both together.

## Open recommendation

Requiring a conventional prefix in PR titles (a CI title lint) would make the minor/patch split meaningful.
It needs the harness agents to title PRs that way, and that lives in `.claude/`, a human-merge path.

## First release of services without a tag

Some services gained their workflow after the others and have no `<name>-v*` tag yet. Check with
`git tag -l '<name>-v*'`. As of 2027-01-01 these already have tags: account-payment, appointment,
billing-invoicing, credit-check, customer-engagement, customer-management, party-management, pocv,
product-catalog-management, qualification, rating, recommendation, service-ordering, shopping-cart (and
self-service). `quote` and `service-catalog` are known to be untagged (no `quote-v*` or `service-catalog-v*`);
the other services are not yet verified, so check each one before relying on this section.

For a service with no tag, a merge to `main` that touches `services/<name>/**` cuts `<name>-v1.0.0`
(semantic-release's first version when no tag exists) and pushes `ghcr.io/rohekood/<name>:<name>-v1.0.0` plus
`latest`. A forced release through `workflow_dispatch` gives `<name>-v0.0.1` instead (`NEW_TAG` in
`_service-ci-template.yml`). Their charts stay disabled in tmf-gitops until that image exists, so gitops
cannot enable `quote` or `service-catalog` yet.

A change to `pkg/**` matches the path filter of every one of the 31 workflows (all carry a `pkg/**` filter), so
31 runs start at once; `mock-providers-ci.yml` is one of them and runs two image jobs (`mock-gis` and
`mock-billing`; on a given event only one of each pair's read-only and write variants runs). The monorepo plugin counts only commits that touch the service directory, so a
`pkg/`-only change starts 31 runs but releases only self-service (see "What triggers a release"); the others end
without building an image.

`mock-providers` is not a service and has no `services/mock-providers/`. `mock-providers-ci.yml` calls the template
twice: `mock-gis` (`service_path` `services/qualification/cmd/mock-gis`, built from `services/qualification/Dockerfile`)
and `mock-billing` (`services/pocv/cmd/mock-billing`, `services/pocv/Dockerfile`), each with `CMD_PATH` pointing at
the mock binary. Both already have tags (`mock-gis-v1.0.0`, `mock-billing-v1.0.0`), so the untagged-service steps
above do not apply. Because the monorepo plugin counts only commits under the `service_path` (the `cmd/mock-*/`
directory), a change to the Dockerfile, `go.mod`/`go.sum` or `pkg/**` runs the workflow but releases nothing; force a
patch release with `workflow_dispatch` on `main` (see `releases/README.md`).

To cut the first release of a service (owner action; tags and releases are never created by hand or by agents),
pick one path:

1. Merge path: merge any change under `services/<name>/` to `main`. Then confirm the run went green, the tag
   `<name>-v1.0.0` exists, and `ghcr.io/rohekood/<name>:<name>-v1.0.0` is pullable.
2. Dispatch path: run `<name>-ci.yml` from the Actions tab on `main`. Then confirm the run went green, the tag
   `<name>-v0.0.1` exists, and `ghcr.io/rohekood/<name>:<name>-v0.0.1` is pullable.
3. Enable the chart in tmf-gitops and add the ImagePolicy for the service (`^<name>-v(.*)$`).

## Chart version bumps

A change under `releases/charts/<chart>/` bumps that chart and the `tmf-platform` umbrella by the same step:
a comment-only, value or doc tweak with no new key or template is a **patch**; a new or changed template, a
new or removed value key or a changed default is a **minor**; a **major** is only for a breaking change an
operator must act on; a lock-only `Chart.lock` refresh bumps nothing. The full rule and the `Chart.lock`
refresh are in [KUBERNETES.md section 6](KUBERNETES.md#6-chart-versions-and-the-umbrella-chartlock).

## Database prechecks before a rollout

Some migrations fail on data the older image allowed. Run the precheck on the live database before the new
image reaches it (Flux rolls images out on its own, so do it before merging the change that ships the
migration, or with the ImageUpdateAutomation suspended); an empty result means the migration applies.

| Service | Migration | Precheck (must return no rows) | If it returns rows |
|---|---|---|---|
| appointment | `000006` (unique live appointment per order) | `SELECT order_id FROM appointments WHERE order_id <> '' AND status <> 'cancelled' GROUP BY order_id HAVING count(*) > 1;` | The migration would fail and the pod would not start. Cancel the extra live appointment of each listed order first (there is no safe automatic choice); see `services/appointment/docs/ARCHITECTURE.md`. |

A new migration with a precheck adds its row here.

## Rollout: what merging the release pipeline sets off

Read this before merging the PR that introduced this section (and before the first merge to `main` that
touches any service listed below). The services have not released for months, so the first release of each is
a big jump.

### 1. Self-service is published, not deployed

Merging publishes `ghcr.io/rohekood/self-service:self-service-v0.24.1-bff` and `...-ui`. It does **not**
deploy them. In `tmf-gitops` the `bff` and `demo-ui` ImageRepositories point at `ghcr.io/rohekood/demo-ui`
(`clusters/dev/images/bff/imagerepository.yaml`, `clusters/dev/images/demo-ui/imagerepository.yaml`) and the
ImagePolicies (`clusters/dev/images/bff/imagepolicy.yaml`, `clusters/dev/images/demo-ui/imagepolicy.yaml`) match
`^demo-ui-v(.*)-(bff|ui)$`. The new tags have a different repository and a different prefix, so Flux ignores
them. tmf-gitops PR #12 (merge `32903a25`) pinned the UI and BFF to the demo-ui 0.24.0 images on purpose, with
temporary `self-service.image.repository` and `bff.image.repository` overrides in
`clusters/dev/release/apps/tmf-platform.yaml`.

Switching is an explicit, separate step, tracked in tmf-gitops task
`restore-ui-after-self-service-rename-followups` (first checklist item): repoint the ImageRepository and
ImagePolicies to `ghcr.io/rohekood/self-service` with the `^self-service-v(.*)-(bff|ui)$` pattern, update the
`$imagepolicy` setters, and drop the temporary overrides. Do that only after `self-service-v0.24.1` exists in
ghcr, and not before the gateway route is verified. This repository does not edit tmf-gitops.

### 2. Six gitops-tracked services will auto-deploy a large jump

After this merges, each of customer-management, party-management, pocv, product-catalog-management,
qualification and shopping-cart cuts a patch release on its next merge to `main` that touches its directory.
Each has many unreleased commits since its last tag, so the first release carries all of them.

`tmf-gitops` rolls new tags into the dev cluster with no gate: each service has an ImagePolicy
(`clusters/dev/images/<service>/imagepolicy.yaml`, semver `>=0.0.0-0`, pattern `^<service>-v(.*)$`) and one
ImageUpdateAutomation (`clusters/dev/automation/image-update.yaml`, interval 1m, pushes to `main`) commits the
new tag, after which Flux upgrades the `tmf-platform` HelmRelease
(`clusters/dev/release/apps/tmf-platform.yaml`).

| Service | Last tag | Unreleased commits touching `services/<name>/` | New up-migrations | New `.sql` files (up + down) |
|---|---|---|---|---|
| customer-management | v0.6.0 | 59 | 3 | 6 |
| party-management | v0.7.0 | 70 | 4 | 8 |
| pocv | v0.5.3 | 98 | 10 | 21 |
| product-catalog-management | v0.6.0 | 59 | 4 | 8 |
| qualification | v0.7.0 | 70 | 4 | 8 |
| shopping-cart | v0.5.2 | 66 | 5 | 10 |

Counts are as of this PR. The migration directory is each service's
`internal/infrastructure/postgres/migrations/`. The ".sql files" column counts up and down files added since the
tag (pocv's 21 is 10 up and 11 down files; its `000001_init_schema.up.sql` was
also modified in place, which does not rerun on a database that is already at version 1, so review it). Migrations
run on pod start and are up-only in production: there is no automatic down path, so a rollback of the image does
not roll back the schema (`docs/architecture/MIGRATIONS.md`).

Reproduce the numbers (run in a full clone, tags fetched):

```sh
for s in customer-management party-management pocv product-catalog-management qualification shopping-cart; do
  t=$(git tag -l "$s-v*" --sort=-v:refname | head -1)
  echo "$s $t commits=$(git rev-list --count $t..HEAD -- services/$s)" \
    "up_migrations=$(git diff --name-only --diff-filter=A $t HEAD -- services/$s | grep -E 'migrations?/.*\.up\.sql$' | wc -l)" \
    "sql_files=$(git diff --name-only --diff-filter=A $t HEAD -- services/$s | grep -cE 'migrations?/.*\.sql$')"
done
```

### 3. RabbitMQ topology must exist first

The cluster sets `RABBITMQ_PASSIVE_DECLARE=true` (`clusters/dev/release/apps/tmf-platform.yaml`), so a service
cannot create its queues, and a missing or differently configured queue, dead-letter exchange or binding sends
the pod into `CrashLoopBackOff` (see `scripts/rabbitmq/README.md`). `scripts/rabbitmq/definitions.json` was
added on 2026-12-21, after every one of these tags, so there is no per-tag topology to diff. The reliable delta
is what `definitions.json` has that gitops does not, which the drift check prints:

```sh
scripts/check-rabbitmq-gitops-sync.sh <tmf-gitops checkout>   # needs python3-yaml; read-only
```

Result at this PR (`reverse:` lines are objects `definitions.json` has and gitops lacks for the service):

| Service | Topology to provision before it starts |
|---|---|
| customer-management | `customer_rpc_queue`: arguments differ (add the dead-letter arguments), plus `customer_rpc_queue.dlx`, `customer_rpc_queue.dlq` and their binding; binding `tmf.customer` -> `customer.commands` (`cmd.customer.patch`) is in gitops but not in `definitions.json` (gitops is ahead, no action) |
| party-management | none found |
| pocv | `q.pocv.saga` and `q.pocv.rpc`: arguments differ; add `q.pocv.saga.dlx`, `q.pocv.rpc.dlx`, `q.pocv.saga.dlq`, `q.pocv.rpc.dlq` and the two dlx -> dlq bindings |
| product-catalog-management | `catalog_commands`, `catalog_queries`, `catalog_rpc_queue`: arguments differ; add the three `.dlx` exchanges, three `.dlq` queues and three dlx -> dlq bindings |
| qualification | `q.qual.command`, `q.qual.rpc`: arguments differ; add the two `.dlx`, two `.dlq` and two bindings |
| shopping-cart | `q.cart.commands`, `q.cart.catalog.sync`, `q.cart.rpc.v2`: arguments differ; add three `.dlx`, three `.dlq`, three bindings, and binding `ex.domain.commerce` -> `q.cart.commands` (`cmd.cart.price.update`) |
| bff (self-service) | `q.bff.events`: arguments differ; add `q.bff.events.dlx`, `q.bff.events.dlq`, their binding, and bindings `ex.domain.commerce` (`evt.cart.item.add_failed`), `ex.domain.market` (`evt.qual.#`), `ex.domain.order` (`evt.order.saga.#`) |

Changing the arguments of an existing queue is not possible in place: RabbitMQ refuses a redeclare with
different arguments (`PRECONDITION_FAILED`), so those queues must be drained and deleted, then recreated from
`definitions.json`. Do this per queue with the writers stopped. The drift check lists only queues of services that have a folder in gitops, so for pocv (whose saga now
spans credit, order and payment) also compare every queue its pod declares against the broker before rolling it.

### 4. Staged procedure

Do these in order. Nothing here is automated; all gitops changes are made in the tmf-gitops repository by its
owner.

1. **Suspend automatic rollout before merging.**
   ```sh
   flux suspend image update tmf-gitops-update -n flux-system        # stops Flux committing new tags to main
   # belt and braces: stop scanning the six registries
   for s in customer-management party-management pocv product-catalog-management qualification shopping-cart; do
     flux suspend image repository $s -n flux-system
   done
   flux get image update -n flux-system                               # expect SUSPENDED True
   # also freeze the chart and values: see the note below
   flux suspend helmrelease tmf-platform -n tmf
   flux get helmrelease tmf-platform -n tmf                           # expect SUSPENDED True
   ```
   The `tmf-platform` HelmRelease (namespace `tmf`, interval 5m) takes its chart and values from tmf-ai-demo
   `main`, so chart or values changes merged to main deploy continuously and are not stopped by the image
   suspends. That is how the self-service rename broke the UI. Suspending the HelmRelease keeps anything merged
   during the rollout from deploying until you resume it. The Deployments are named `tmf-platform-<service>`
   (for example `tmf-platform-customer-management`, `tmf-platform-pocv`, `tmf-platform-bff`).
   Without the flux CLI: `kubectl -n flux-system patch imageupdateautomation tmf-gitops-update --type merge -p '{"spec":{"suspend":true}}'`
   and the same patch on `imagerepository <service>` and, with `-n tmf`, on `helmrelease tmf-platform`.
2. **Merge, then let the releases happen.** Tags and images appear in ghcr; nothing deploys while suspended.
   Check each tag exists (`git ls-remote --tags origin '<service>-v*'`).
3. **Provision the RabbitMQ topology** from section 3 (apply the missing exchanges, queues and bindings; recreate
   the queues whose arguments differ). Re-run the drift check until it reports no `reverse:` lines for the
   service being rolled.
4. **Back up the databases** per `docs/BACKUP_RESTORE.md` section 4: `scripts/pg-backup.sh backup <dir>`, then
   `scripts/pg-backup.sh verify <dir>`, copy off-host. The migrations are up-only, so this backup is the rollback
   for the schema.
5. **Un-suspend one service at a time, in this order**: product-catalog-management, party-management,
   customer-management, qualification, shopping-cart, pocv (pocv last, it has the most migrations and the saga).

   *Before the first service*, review what merged to `main` since step 1 (`git log <step-1 commit>..origin/main
   -- releases/charts/tmf-platform`, plus any values the HelmRelease reads), then resume the HelmRelease. While it
   is suspended helm-controller ignores the tag bumps the ImageUpdateAutomation commits, so nothing would roll
   out:
   ```sh
   flux resume helmrelease tmf-platform -n tmf
   ```
   This is safe for the other services because their ImageRepositories are still suspended, so their tags do not
   change, and Helm only rolls Deployments whose pod template changed. **Warning:** a chart or values change on
   `main` that touches another service's pod template (image, env, probes, resources, labels, ...) rolls that
   service the moment you resume. Resolve or accept those changes first; do not resume blind.

   Then, for each service:
   ```sh
   flux resume image repository <service> -n flux-system
   flux resume image update tmf-gitops-update -n flux-system   # only for the first service; the other
                                                              # ImageRepositories stay suspended
   flux reconcile image repository <service> -n flux-system   # scans ghcr and selects the new tag
   # the automation then commits the new tag to tmf-gitops main (interval 1m); carry that commit through:
   flux reconcile image update tmf-gitops-update -n flux-system   # run it now instead of waiting
   flux reconcile source git tmf-gitops -n flux-system            # fetch the commit (clusters/dev/automation/gitrepository.yaml)
   flux reconcile kustomization <name> -n <namespace> --with-source   # only if the cluster has one, see below
   flux reconcile helmrelease tmf-platform -n tmf                 # roll the new tag
   kubectl -n tmf rollout status deploy/tmf-platform-<service> --timeout=5m
   kubectl -n tmf logs deploy/tmf-platform-<service> --tail=50              # migrations applied, no PRECONDITION_FAILED
   ```
   Which object applies the commit: tmf-gitops contains **no** Flux Kustomization (checked read-only with
   `git -C <tmf-gitops> show origin/main:clusters/...`: `clusters/dev` holds only a kustomize `kustomization.yaml`,
   no `flux-system` directory, and its README applies `clusters/dev/release` with `kubectl apply`). The
   `tmf-gitops` GitRepository (namespace `flux-system`) is only the automation's push target. So find out which
   object, if any, applies it: `flux get kustomizations -A`. If one has path `./clusters/dev` (or
   `./clusters/dev/release`), use its name and namespace in the Kustomization line above. If none exists, apply
   the committed HelmRelease yourself from an up-to-date tmf-gitops checkout:
   `kubectl apply -f clusters/dev/release/apps/tmf-platform.yaml`. Alternatively skip the manual reconciles and
   wait until the ImageUpdateAutomation commit has landed on `main` and been applied by that mechanism, then
   reconcile the HelmRelease.
   Verify `/healthz`, the queue consumers in the RabbitMQ management UI, and a smoke path through the UI before
   resuming the next service.
6. **Roll back if needed.** Re-suspend the automation and the image repositories so nothing re-bumps the tag:
   `flux suspend image update tmf-gitops-update -n flux-system` and `flux suspend image repository <service>
   -n flux-system` for every service. Revert the tag in `tmf-gitops` (the ImageUpdateAutomation commit) to the
   previous version. Then do the same review of what merged to `main` as in step 5, and resume or reconcile the
   HelmRelease so the revert actually deploys (`flux resume helmrelease tmf-platform -n tmf` if it is suspended,
   otherwise `flux reconcile helmrelease tmf-platform -n tmf`, after the same git source and Kustomization
   reconciles as in step 5). A suspended HelmRelease would never deploy the revert. If the new version applied
   migrations, the older image runs against the newer schema: if that is not compatible, restore the database
   from the step 4 backup (`docs/BACKUP_RESTORE.md` section 5) instead. Then fix forward.

After all six are rolled and stable, resume the remaining image repositories (the HelmRelease is already
resumed from step 5), and, as a separate step, do the self-service switch described in section 1.

### 5. Services that must roll in a fixed order

A service that publishes an event whose meaning a consumer must understand first is released after that
consumer; rolling them together or the other way round has a visible effect.

| First | Then | Why |
|---|---|---|
| resource-inventory (the release that retires only the items an `evt.resource.order.cancelled` lists, `gap-025-resource-allocation-delete-action`) | resource-allocation (the delete action, migration 000006) | An older resource-inventory retires every resource of the order on any cancelled event, so one partial release (`cancelResourceOrder` with `orderItem`) would retire the resources of the items that are still held. |
| every replica of resource-allocation on migration 000006 or newer | resource-allocation migrations 000007 and 000008 (`resource_order_items_cancelled_at_check`) | The constraint refuses an item cancelled without a date, which is what every older image writes; see `services/resource-allocation/docs/ARCHITECTURE.md` section 4. Do not roll back to an image older than 000006 afterwards. |

No resource-allocation image older than #943 was ever released (no `resource-allocation-v*` tag exists and no
environment runs the service via gitops), so migrations 000007 and 000008 may ship with the first release that
carries 000006; once a tag is deployed, the contract-after-expand rule of MIGRATIONS.md section 3 applies to every
later contract step.

The chart notes (`templates/NOTES.txt`) of resource-inventory and resource-allocation and the `raise-gitops-resource-inventory-chart-items`
task carry the same order for the tmf-gitops deployment.
