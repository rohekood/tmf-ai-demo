# Releasing

Every service with a CI workflow in `.github/workflows/` is released by semantic-release on each push to `main`
that touches `services/<name>/**` or `pkg/**`. A release creates the git tag `<name>-v<semver>`, a GitHub
release, and the container images that Kubernetes pulls.

| Service | Workflow | Tag | Images (ghcr.io/rohekood/...) |
|---|---|---|---|
| self-service | `self-service-ci.yml` | `self-service-v<semver>` | `self-service:<tag>-bff`, `self-service:<tag>-ui` (also `latest-bff`, `latest-ui`) |
| customer-management, party-management, pocv, product-catalog-management, qualification, shopping-cart | `<name>-ci.yml` through `_service-ci-template.yml` | `<name>-v<semver>` | `<name>:<tag>` (also `latest`) |

Services without a workflow (account-payment, credit-check, and the other newer ones) have no release pipeline
yet; their charts cannot pull a published image until one is added.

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

## Open recommendation

Requiring a conventional prefix in PR titles (a CI title lint) would make the minor/patch split meaningful.
It needs the harness agents to title PRs that way, and that lives in `.claude/`, a human-merge path.
