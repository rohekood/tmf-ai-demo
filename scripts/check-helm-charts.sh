#!/usr/bin/env bash
# Lints and renders every chart under releases/charts (and the tmf-platform umbrella) twice:
# with defaults, then with the autoscaling / podDisruptionBudget / networkPolicy flags on.
# Asserts the defaults render no HPA, PDB or NetworkPolicy (opt-in only), the flags render them,
# every container carries cpu/memory requests and a resources.limits.memory (parsed from the
# rendered YAML, so a memory request alone does not count), the bff defaults to the shared
# events-queue mode and refuses to scale there (HPA flag or replicaCount > 1) but scales in the
# opt-in exclusive mode, no workload mounts its service account token by default, and (when kubeconform is on PATH)
# that every rendered manifest is schema-valid. Works on a temp copy so `helm dependency update`
# never leaves charts/ behind in the repository.
# Prerequisites: helm, python3 with PyYAML and perl (has_guard strips template comments with it); kubeconform is optional.
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cp -R "$repo/releases/charts" "$tmp/charts"
cd "$tmp/charts"
rm -rf tmf-platform/charts

command -v perl >/dev/null || { echo "FAIL: this script needs perl on PATH (has_guard strips {{/* */}} template comments with it)" >&2; exit 1; }
python3 -I -c 'import yaml' 2>/dev/null || { echo "FAIL: this script needs python3 with PyYAML (python3 -c 'import yaml' failed)" >&2; exit 1; }
# Chart.lock must agree with the subcharts: every locked version equals the subchart's Chart.yaml
# version, and `helm dependency build` (which restores exactly what the lock pins and rejects a lock
# whose digest no longer matches the umbrella's dependencies) succeeds. Runs before the update below
# refreshes the lock on the temp copy. Fix: helm dependency update releases/charts/tmf-platform and
# commit only Chart.lock (see docs/KUBERNETES.md, "Chart versions and the umbrella Chart.lock").
stale_lock=$(python3 -I -c '
import sys, yaml
root = sys.argv[1]
lock = yaml.safe_load(open(root + "/tmf-platform/Chart.lock"))
for d in lock.get("dependencies") or []:
    sub = yaml.safe_load(open("%s/%s/Chart.yaml" % (root, d["name"])))
    if str(sub["version"]) != str(d["version"]):
        print("%s: Chart.lock pins %s but %s/Chart.yaml is %s" % (d["name"], d["version"], d["name"], sub["version"]))
' "$tmp/charts")
if [ -n "$stale_lock" ]; then
  echo "$stale_lock" >&2
  echo "FAIL: releases/charts/tmf-platform/Chart.lock is stale; run 'helm dependency update releases/charts/tmf-platform' and commit Chart.lock only" >&2
  exit 1
fi
helm dependency build tmf-platform >/dev/null 2>"$tmp/build.err" || { cat "$tmp/build.err" >&2; echo "FAIL: 'helm dependency build tmf-platform' fails; refresh Chart.lock with 'helm dependency update releases/charts/tmf-platform'" >&2; exit 1; }
rm -rf tmf-platform/charts
helm dependency update tmf-platform >/dev/null
count() { grep -c "^kind: $1\$" "$2" || true; }
fail() { echo "FAIL: $*" >&2; exit 1; }
# containers_missing_resources FILE: prints "<kind>/<name>/<container>: <what>" for every container
# of every workload in the rendered FILE lacking requests.cpu, requests.memory or limits.memory.
containers_missing_resources() {
  python3 -I -c '
import sys, yaml
for d in yaml.safe_load_all(open(sys.argv[1])):
    if not d or d.get("kind") not in ("Deployment", "StatefulSet", "DaemonSet", "Job", "CronJob"):
        continue
    spec = d["spec"]
    if d["kind"] == "CronJob":
        spec = spec["jobTemplate"]["spec"]
    for c in spec["template"]["spec"].get("containers") or []:
        r = c.get("resources") or {}
        for what, v in (("requests.cpu", (r.get("requests") or {}).get("cpu")),
                        ("requests.memory", (r.get("requests") or {}).get("memory")),
                        ("limits.memory", (r.get("limits") or {}).get("memory"))):
            if not v:
                print("%s/%s/%s: no %s" % (d["kind"], d["metadata"]["name"], c["name"], what))
' "$1"
}
# token_mounted FILE: prints "<kind>/<name>" for every workload in the rendered FILE whose pod spec
# does not set automountServiceAccountToken: false (no service calls the Kubernetes API).
token_mounted() {
  python3 -I -c '
import sys, yaml
for d in yaml.safe_load_all(open(sys.argv[1])):
    if not d or d.get("kind") not in ("Deployment", "StatefulSet", "DaemonSet", "Job", "CronJob"):
        continue
    spec = d["spec"]
    if d["kind"] == "CronJob":
        spec = spec["jobTemplate"]["spec"]
    if spec["template"]["spec"].get("automountServiceAccountToken") is not False:
        print("%s/%s" % (d["kind"], d["metadata"]["name"]))
' "$1"
}
# env_value FILE NAME: prints the value of env var NAME on the first container of the first
# Deployment in the rendered FILE (nothing when absent). Parsed, so no grep context window.
env_value() {
  python3 -I -c '
import sys, yaml
for d in yaml.safe_load_all(open(sys.argv[1])):
    if d and d.get("kind") == "Deployment":
        for e in d["spec"]["template"]["spec"]["containers"][0].get("env") or []:
            if e.get("name") == sys.argv[2]:
                print(e.get("value", ""))
        break
' "$1" "$2"
}
# precheck_without_credit_check FILE: prints a message when the rendered umbrella FILE has a
# Deployment with CREDIT_PRECHECK_ENABLED=true but no credit-check Deployment (the BFF fails closed,
# so every checkout would be refused). Prints nothing when consistent.
precheck_without_credit_check() {
  python3 -I -c '
import sys, yaml
on, has_cc = [], False
for d in yaml.safe_load_all(open(sys.argv[1])):
    if not d or d.get("kind") != "Deployment":
        continue
    name = d["metadata"]["name"]
    if name.endswith("credit-check"):
        has_cc = True
    for c in d["spec"]["template"]["spec"].get("containers") or []:
        for e in c.get("env") or []:
            if e.get("name") == "CREDIT_PRECHECK_ENABLED" and str(e.get("value")).lower() == "true":
                on.append(name)
if on and not has_cc:
    print("%s has CREDIT_PRECHECK_ENABLED=true but no credit-check workload is rendered" % ", ".join(on))
' "$1"
}
# yaml_path FILE KIND PATH: prints the value at the dotted PATH (e.g. spec.behavior.scaleDown.x) of the
# first KIND document in FILE, or nothing when any segment is missing. FILE may be a rendered manifest
# or a values.yaml (KIND "-" selects the first document whatever its kind).
yaml_path() {
  python3 -I -c '
import sys, yaml
for d in yaml.safe_load_all(open(sys.argv[1])):
    if d and (sys.argv[2] == "-" or d.get("kind") == sys.argv[2]):
        for k in sys.argv[3].split("."):
            if not isinstance(d, dict) or k not in d:
                sys.exit(0)
            d = d[k]
        print(d)
        break
' "$1" "$2" "$3"
}
kc() { if command -v kubeconform >/dev/null; then kubeconform -strict -summary "$1" >/dev/null || fail "kubeconform rejected $1"; fi; }

# True when the template holds the no-metrics guard outside {{/* */}} comments (a comment quoting the
# guard must not satisfy the structural check).
has_guard() {
  local body
  body=$(perl -0pe 's/\{\{-?\s*\/\*.*?\*\/\s*-?\}\}//gs' "$1") || return 1
  [[ $body == *'fail "autoscaling.enabled needs'* ]]
}
printf '%s\n' '{{/* fail "autoscaling.enabled needs x */}}' >"$tmp/guard.comment.yaml"
has_guard "$tmp/guard.comment.yaml" && fail "has_guard accepts a commented-out guard"
printf '%s\n' '{{- if not .Values.x }}' '{{- fail "autoscaling.enabled needs x" }}' '{{- end }}' >"$tmp/guard.real.yaml"
has_guard "$tmp/guard.real.yaml" || fail "has_guard rejects a real guard"
printf '%s\n' '{{- /* fail "autoscaling.enabled needs x" */ -}}' >"$tmp/guard.trim.yaml"
has_guard "$tmp/guard.trim.yaml" && fail "has_guard accepts a guard commented out with trim markers"
printf '%s\n' '{{/*' '  fail "autoscaling.enabled needs x"' '*/}}' >"$tmp/guard.multiline.yaml"
has_guard "$tmp/guard.multiline.yaml" && fail "has_guard accepts a guard inside a multi-line comment"
printf '%s\n' '{{- /* note */ -}}' '{{- fail "autoscaling.enabled needs x" }}' >"$tmp/guard.after.yaml"
has_guard "$tmp/guard.after.yaml" || fail "has_guard rejects a real guard that follows a trim-marker comment"

mocks=" mock-billing mock-gis "
# Charts with no HPA: the mocks must stay one consumer.
noscale="$mocks"
for c in */; do
  c=${c%/}
  helm lint "$c" >/dev/null || fail "helm lint $c"
  # Every chart that ships an HPA template must carry the no-metrics guard (charts share no library
  # chart, so each hpa.yaml holds its own copy; this is the backstop that stops a new chart forgetting it).
  if [ -f "$c/templates/hpa.yaml" ]; then
    has_guard "$c/templates/hpa.yaml" || fail "$c/templates/hpa.yaml lacks the autoscaling.enabled no-metrics guard"
  fi
  # Charts that refuse to render without settings the service cannot start without: the defaults
  # render with those settings (and the refusal itself is checked below).
  dargs=()
  [ "$c" = account-payment ] && dargs=(--set env.authIssuerUrl=https://t.example/ --set env.authAudience=aud)
  helm template r "$c" "${dargs[@]}" >"$tmp/$c.default.yaml" || fail "helm template $c (defaults)"
  for k in NetworkPolicy HorizontalPodAutoscaler PodDisruptionBudget; do
    [ "$(count $k "$tmp/$c.default.yaml")" = 0 ] || fail "$c renders $k by default"
  done
  kc "$tmp/$c.default.yaml"

  if [ "$c" = tmf-platform ]; then
    # Umbrella consistency: the BFF pre-check fails closed, so it may only be on when credit-check is deployed.
    [ -z "$(precheck_without_credit_check "$tmp/tmf-platform.default.yaml")" ] || fail "tmf-platform default: $(precheck_without_credit_check "$tmp/tmf-platform.default.yaml")"
    [ "$(grep -A1 'name: CREDIT_PRECHECK_ENABLED' "$tmp/tmf-platform.default.yaml" | grep -c 'value: "false"')" = 1 ] || fail "tmf-platform default: BFF CREDIT_PRECHECK_ENABLED is not false"
    helm template r tmf-platform --set credit-check.enabled=true --set bff.env.creditPrecheckEnabled=true >"$tmp/umb.cc.yaml" || fail "tmf-platform does not render with credit-check on"
    [ -z "$(precheck_without_credit_check "$tmp/umb.cc.yaml")" ] || fail "tmf-platform credit-check on: $(precheck_without_credit_check "$tmp/umb.cc.yaml")"
    [ "$(grep -A1 'name: CREDIT_PRECHECK_ENABLED' "$tmp/umb.cc.yaml" | grep -c 'value: "true"')" = 1 ] || fail "tmf-platform credit-check on: BFF CREDIT_PRECHECK_ENABLED is not true"
    grep -q '^  name: .*credit-check$' "$tmp/umb.cc.yaml" || fail "tmf-platform credit-check on: no credit-check workload rendered"
    helm template r tmf-platform --set credit-check.enabled=true --set bff.env.creditPrecheckEnabled=false >"$tmp/umb.off.yaml" || fail "tmf-platform does not render with the pre-check opted out"
    [ -z "$(precheck_without_credit_check "$tmp/umb.off.yaml")" ] || fail "tmf-platform pre-check opt-out: $(precheck_without_credit_check "$tmp/umb.off.yaml")"
    # The guard itself must catch the inconsistent combination.
    helm template r tmf-platform --set bff.env.creditPrecheckEnabled=true >"$tmp/umb.bad.yaml" || fail "tmf-platform does not render with the pre-check only"
    [ -n "$(precheck_without_credit_check "$tmp/umb.bad.yaml")" ] || fail "umbrella guard did not flag pre-check on without credit-check"
    # appointment: off by default; enabling it without the auth settings must fail, with them it renders.
    grep -q '^  name: .*appointment$' "$tmp/tmf-platform.default.yaml" && fail "tmf-platform renders appointment by default"
    helm template r tmf-platform --set appointment.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders appointment without env.authIssuerUrl/authAudience"
    helm template r tmf-platform --set appointment.enabled=true --set appointment.env.authIssuerUrl=https://t.example/ >/dev/null 2>&1 && fail "tmf-platform renders appointment without env.authAudience"
    helm template r tmf-platform --set appointment.enabled=true --set appointment.env.authIssuerUrl=https://t.example/ --set appointment.env.authAudience=aud >"$tmp/umb.appt.yaml" || fail "tmf-platform does not render with appointment on"
    grep -q '^  name: .*appointment$' "$tmp/umb.appt.yaml" || fail "tmf-platform appointment on: no appointment workload rendered"
    # assurance: same auth guard as appointment.
    grep -q '^  name: .*assurance$' "$tmp/tmf-platform.default.yaml" && fail "tmf-platform renders assurance by default"
    helm template r tmf-platform --set assurance.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders assurance without env.authIssuerUrl/authAudience"
    helm template r tmf-platform --set assurance.enabled=true --set assurance.env.authIssuerUrl=https://t.example/ >/dev/null 2>&1 && fail "tmf-platform renders assurance without env.authAudience"
    helm template r tmf-platform --set assurance.enabled=true --set assurance.env.authIssuerUrl=https://t.example/ --set assurance.env.authAudience=aud >"$tmp/umb.assur.yaml" || fail "tmf-platform does not render with assurance on"
    grep -q '^  name: .*assurance$' "$tmp/umb.assur.yaml" || fail "tmf-platform assurance on: no assurance workload rendered"
    # customer-engagement: same auth guard as appointment and assurance.
    grep -q '^  name: .*customer-engagement$' "$tmp/tmf-platform.default.yaml" && fail "tmf-platform renders customer-engagement by default"
    helm template r tmf-platform --set customer-engagement.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders customer-engagement without env.authIssuerUrl/authAudience"
    helm template r tmf-platform --set customer-engagement.enabled=true --set customer-engagement.env.authIssuerUrl=https://t.example/ >/dev/null 2>&1 && fail "tmf-platform renders customer-engagement without env.authAudience"
    helm template r tmf-platform --set customer-engagement.enabled=true --set customer-engagement.env.authIssuerUrl=https://t.example/ --set customer-engagement.env.authAudience=aud >"$tmp/umb.ce.yaml" || fail "tmf-platform does not render with customer-engagement on"
    grep -q '^  name: .*customer-engagement$' "$tmp/umb.ce.yaml" || fail "tmf-platform customer-engagement on: no customer-engagement workload rendered"
    # product-configurator: off by default, no auth guard (its API has no authentication yet), renders when enabled.
    grep -q '^  name: .*product-configurator$' "$tmp/tmf-platform.default.yaml" && fail "tmf-platform renders product-configurator by default"
    helm template r tmf-platform --set product-configurator.enabled=true >"$tmp/umb.pc.yaml" || fail "tmf-platform does not render with product-configurator on"
    grep -q '^  name: .*product-configurator$' "$tmp/umb.pc.yaml" || fail "tmf-platform product-configurator on: no product-configurator workload rendered"
    # geo-address: off by default; enabling it needs the id key secret (env.idKey.secretKey) and refuses mock-gis next to it.
    grep -q '^  name: .*geo-address$' "$tmp/tmf-platform.default.yaml" && fail "tmf-platform renders geo-address by default"
    helm template r tmf-platform --set geo-address.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders geo-address without env.idKey.secretKey"
    helm template r tmf-platform --set geo-address.enabled=true --set geo-address.env.idKey.secretKey=GEO_ADDRESS_ID_KEY --set mock-gis.enabled=true >"$tmp/umb.geomock.out" 2>&1 && fail "tmf-platform renders geo-address next to mock-gis"
    grep -q 'both answer every query.gis.geography.check' "$tmp/umb.geomock.out" || fail "tmf-platform geo-address + mock-gis fails without the guard message"
    helm template r tmf-platform --set geo-address.enabled=true --set geo-address.env.idKey.secretKey=GEO_ADDRESS_ID_KEY >"$tmp/umb.geo.yaml" || fail "tmf-platform does not render with geo-address on"
    grep -q '^  name: .*geo-address$' "$tmp/umb.geo.yaml" || fail "tmf-platform geo-address on: no geo-address workload rendered"
    grep -q '^  name: .*mock-gis$' "$tmp/umb.geo.yaml" && fail "tmf-platform geo-address on renders mock-gis"
    # account-payment: off by default; enabling it needs the auth settings of the operator's refund route.
    helm template r tmf-platform --set account-payment.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders account-payment without settings"
    helm template r tmf-platform --set account-payment.enabled=true --set account-payment.env.authIssuerUrl=https://t.example/ >/dev/null 2>&1 && fail "tmf-platform renders account-payment without env.authAudience"
    helm template r tmf-platform --set account-payment.enabled=true --set account-payment.env.authAudience=aud >/dev/null 2>&1 && fail "tmf-platform renders account-payment without env.authIssuerUrl"
    helm template r tmf-platform --set account-payment.enabled=true --set account-payment.env.authIssuerUrl=https://t.example/ --set account-payment.env.authAudience=aud >/dev/null 2>&1 || fail "tmf-platform does not render with account-payment on"
    # billing-invoicing: off by default; enabling it needs the auth settings and env.ratingUrl (no rating chart yet).
    grep -q '^  name: .*billing-invoicing$' "$tmp/tmf-platform.default.yaml" && fail "tmf-platform renders billing-invoicing by default"
    helm template r tmf-platform --set billing-invoicing.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders billing-invoicing without settings"
    helm template r tmf-platform --set billing-invoicing.enabled=true --set billing-invoicing.env.accountPayment.clientId=coll --set billing-invoicing.env.ratingUrl=http://rating:8080 --set billing-invoicing.env.accountPaymentUrl=http://account-payment:8080 --set billing-invoicing.env.authIssuerUrl=https://t.example/ >/dev/null 2>&1 && fail "tmf-platform renders billing-invoicing without env.authAudience"
    helm template r tmf-platform --set billing-invoicing.enabled=true --set billing-invoicing.env.accountPayment.clientId=coll --set billing-invoicing.env.ratingUrl=http://rating:8080 --set billing-invoicing.env.accountPaymentUrl=http://account-payment:8080 --set billing-invoicing.env.authAudience=aud >/dev/null 2>&1 && fail "tmf-platform renders billing-invoicing without env.authIssuerUrl"
    helm template r tmf-platform --set billing-invoicing.enabled=true --set billing-invoicing.env.authIssuerUrl=https://t.example/ --set billing-invoicing.env.authAudience=aud --set billing-invoicing.env.accountPaymentUrl=http://account-payment:8080 >/dev/null 2>&1 && fail "tmf-platform renders billing-invoicing without env.ratingUrl"
    helm template r tmf-platform --set billing-invoicing.enabled=true --set billing-invoicing.env.accountPayment.clientId=coll --set billing-invoicing.env.ratingUrl=http://rating:8080 --set billing-invoicing.env.authIssuerUrl=https://t.example/ --set billing-invoicing.env.authAudience=aud --set billing-invoicing.env.rating.tokenUrl=https://t.example/oauth/token --set billing-invoicing.env.rating.clientId=bill >/dev/null 2>&1 && fail "tmf-platform renders billing-invoicing without env.accountPaymentUrl"
    helm template r tmf-platform --set billing-invoicing.enabled=true --set billing-invoicing.env.accountPayment.clientId=coll --set billing-invoicing.env.ratingUrl=http://rating:8080 --set billing-invoicing.env.accountPaymentUrl=http://account-payment:8080 --set billing-invoicing.env.authIssuerUrl=https://t.example/ --set billing-invoicing.env.authAudience=aud --set billing-invoicing.env.rating.clientId=bill >/dev/null 2>&1 && fail "tmf-platform renders billing-invoicing without env.rating.tokenUrl"
    helm template r tmf-platform --set billing-invoicing.enabled=true --set billing-invoicing.env.accountPayment.clientId=coll --set billing-invoicing.env.ratingUrl=http://rating:8080 --set billing-invoicing.env.accountPaymentUrl=http://account-payment:8080 --set billing-invoicing.env.authIssuerUrl=https://t.example/ --set billing-invoicing.env.authAudience=aud --set billing-invoicing.env.rating.tokenUrl=https://t.example/oauth/token >/dev/null 2>&1 && fail "tmf-platform renders billing-invoicing without env.rating.clientId"
    helm template r tmf-platform --set billing-invoicing.enabled=true --set billing-invoicing.env.ratingUrl=http://rating:8080 --set billing-invoicing.env.accountPaymentUrl=http://account-payment:8080 --set billing-invoicing.env.authIssuerUrl=https://t.example/ --set billing-invoicing.env.authAudience=aud --set billing-invoicing.env.rating.tokenUrl=https://t.example/oauth/token --set billing-invoicing.env.rating.clientId=bill >/dev/null 2>&1 && fail "tmf-platform renders billing-invoicing without env.accountPayment.clientId"
    helm template r tmf-platform --set billing-invoicing.enabled=true --set billing-invoicing.env.accountPayment.clientId=coll --set billing-invoicing.env.ratingUrl=http://rating:8080 --set billing-invoicing.env.accountPaymentUrl=http://account-payment:8080 --set billing-invoicing.env.authIssuerUrl=https://t.example/ --set billing-invoicing.env.authAudience=aud --set billing-invoicing.env.rating.tokenUrl=https://t.example/oauth/token --set billing-invoicing.env.rating.clientId=bill >"$tmp/umb.bi.yaml" || fail "tmf-platform does not render with billing-invoicing on"
    grep -q '^  name: .*billing-invoicing$' "$tmp/umb.bi.yaml" || fail "tmf-platform billing-invoicing on: no billing-invoicing workload rendered"
    # agreement: off by default, no auth guard (its API has no authentication yet), renders when enabled.
    grep -q '^  name: .*-agreement$' "$tmp/tmf-platform.default.yaml" && fail "tmf-platform renders agreement by default"
    helm template r tmf-platform --set agreement.enabled=true >"$tmp/umb.agreement.yaml" || fail "tmf-platform does not render with agreement on"
    grep -q '^  name: .*-agreement$' "$tmp/umb.agreement.yaml" || fail "tmf-platform agreement on: no agreement workload rendered"
    # rating: off by default; enabling it needs the auth settings (its API validates bearer tokens).
    grep -q '^  name: .*-rating$' "$tmp/tmf-platform.default.yaml" && fail "tmf-platform renders rating by default"
    helm template r tmf-platform --set rating.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders rating without settings"
    helm template r tmf-platform --set rating.enabled=true --set rating.env.authIssuerUrl=https://t.example/ >/dev/null 2>&1 && fail "tmf-platform renders rating without env.authAudience"
    helm template r tmf-platform --set rating.enabled=true --set rating.env.authAudience=aud >/dev/null 2>&1 && fail "tmf-platform renders rating without env.authIssuerUrl"
    helm template r tmf-platform --set rating.enabled=true --set rating.env.authIssuerUrl=https://t.example/ --set rating.env.authAudience=aud >"$tmp/umb.rating.yaml" || fail "tmf-platform does not render with rating on"
    grep -q '^  name: .*-rating$' "$tmp/umb.rating.yaml" || fail "tmf-platform rating on: no rating workload rendered"
    # rating prices usage through pricing (rating.env.pricing.url): pricing must serve the endpoint and, with its policy on, admit rating.
    RT_ON="--set rating.enabled=true --set rating.env.authIssuerUrl=https://t.example/ --set rating.env.authAudience=aud"
    RT_PR="--set rating.env.pricing.url=http://r-pricing:8080 --set rating.env.pricing.tokenUrl=https://t.example/oauth/token --set rating.env.pricing.clientId=rating"
    PR_ON="--set pricing.enabled=true --set pricing.service.enabled=true --set pricing.env.authIssuerUrl=https://t.example/ --set pricing.env.authAudience=aud"
    # shellcheck disable=SC2086
    {
      helm template r tmf-platform $RT_ON $RT_PR >/dev/null 2>&1 && fail "tmf-platform renders rating env.pricing.url with pricing disabled"
      helm template r tmf-platform $RT_ON $RT_PR --set pricing.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders rating env.pricing.url with no pricing Service"
      helm template r tmf-platform $RT_ON $RT_PR --set rating.env.pricing.external=true >/dev/null 2>&1 || fail "tmf-platform refuses rating env.pricing.url of another release (external=true)"
      helm template r tmf-platform $RT_ON $RT_PR $PR_ON >"$tmp/umb.rating.pricing.yaml" || fail "tmf-platform does not render rating wired to pricing"
      grep -q 'value: "http://r-pricing:8080"$' < <(grep -A1 'name: PRICING_URL$' "$tmp/umb.rating.pricing.yaml") || fail "tmf-platform rating wired to pricing: no PRICING_URL"
      grep -q '^  name: r-pricing$' "$tmp/umb.rating.pricing.yaml" || fail "tmf-platform rating wired to pricing: no pricing Service rendered"
      # With the pricing policy on, it must admit rating (ratingPods, or ingress.from for a rating of another release).
      helm template r tmf-platform $RT_ON $RT_PR $PR_ON --set pricing.networkPolicy.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders rating env.pricing.url with a pricing policy that denies rating"
      helm template r tmf-platform $RT_ON $RT_PR $PR_ON --set pricing.networkPolicy.enabled=true --set pricing.networkPolicy.ingress.ratingPods=true >/dev/null 2>&1 || fail "tmf-platform refuses pricing ratingPods with rating wired"
      helm template r tmf-platform $RT_ON $RT_PR $PR_ON --set pricing.networkPolicy.enabled=true --set 'pricing.networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >/dev/null 2>&1 || fail "tmf-platform refuses pricing ingress.from with rating wired"
      helm template r tmf-platform $RT_ON $PR_ON --set pricing.networkPolicy.enabled=true --set pricing.networkPolicy.ingress.ratingPods=true >/dev/null 2>&1 && fail "tmf-platform renders pricing ratingPods without rating env.pricing.url"
    }
    # product-inventory: off by default; enabling it needs the auth settings (its API validates bearer tokens).
    grep -q '^  name: .*-product-inventory$' "$tmp/tmf-platform.default.yaml" && fail "tmf-platform renders product-inventory by default"
    helm template r tmf-platform --set product-inventory.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders product-inventory without settings"
    helm template r tmf-platform --set product-inventory.enabled=true --set product-inventory.env.authIssuerUrl=https://t.example/ >/dev/null 2>&1 && fail "tmf-platform renders product-inventory without env.authAudience"
    helm template r tmf-platform --set product-inventory.enabled=true --set product-inventory.env.authAudience=aud >/dev/null 2>&1 && fail "tmf-platform renders product-inventory without env.authIssuerUrl"
    PI_ON="--set product-inventory.enabled=true --set product-inventory.env.authIssuerUrl=https://t.example/ --set product-inventory.env.authAudience=aud"
    # shellcheck disable=SC2086
    {
      helm template r tmf-platform $PI_ON >"$tmp/umb.pi.yaml" || fail "tmf-platform does not render with product-inventory on"
      grep -q '^  name: .*-product-inventory$' "$tmp/umb.pi.yaml" || fail "tmf-platform product-inventory on: no product-inventory workload rendered"
      # The caller peers are opt-in and each needs its caller rendered by this release.
      helm template r tmf-platform $PI_ON --set product-inventory.networkPolicy.enabled=true --set product-inventory.networkPolicy.ingress.bffPods=true --set bff.enabled=false >/dev/null 2>&1 && fail "tmf-platform renders product-inventory bffPods with the bff disabled"
      B_PI="--set bff.env.productInventory.url=http://r-product-inventory:8080 --set bff.env.productInventory.clientId=bff"
      helm template r tmf-platform $PI_ON --set product-inventory.networkPolicy.enabled=true --set product-inventory.networkPolicy.ingress.bffPods=true >/dev/null 2>&1 && fail "tmf-platform renders product-inventory bffPods without the bff url"
      helm template r tmf-platform $PI_ON --set product-inventory.networkPolicy.enabled=true --set product-inventory.networkPolicy.ingress.bffPods=true $B_PI >"$tmp/umb.pi.bff.yaml" || fail "tmf-platform refuses product-inventory bffPods with the bff wired"
      grep -q 'name: PRODUCT_INVENTORY_URL$' "$tmp/umb.pi.bff.yaml" || fail "tmf-platform product-inventory wired: the bff has no PRODUCT_INVENTORY_URL"
      # The bff url with the product-inventory policy on needs a way in: bffPods, or ingress.from for a bff of another release.
      helm template r tmf-platform $PI_ON --set product-inventory.networkPolicy.enabled=true $B_PI >/dev/null 2>&1 && fail "tmf-platform renders the bff product-inventory url with a policy that denies the bff"
      helm template r tmf-platform $PI_ON --set product-inventory.networkPolicy.enabled=true --set 'product-inventory.networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' $B_PI >/dev/null 2>&1 || fail "tmf-platform refuses the bff product-inventory url admitted through ingress.from"
      helm template r tmf-platform $PI_ON $B_PI >/dev/null 2>&1 || fail "tmf-platform refuses the bff product-inventory url with the policy off"
      helm template r tmf-platform $PI_ON --set product-inventory.networkPolicy.enabled=true --set product-inventory.networkPolicy.ingress.orderManagementPods=true >/dev/null 2>&1 && fail "tmf-platform renders product-inventory orderManagementPods with order-management disabled"
      helm template r tmf-platform $PI_ON --set product-inventory.networkPolicy.enabled=true --set product-inventory.networkPolicy.ingress.orderManagementPods=true --set order-management.enabled=true --set order-management.env.authIssuerUrl=https://t.example/ --set order-management.env.authAudience=aud >/dev/null 2>&1 || fail "tmf-platform refuses product-inventory orderManagementPods with order-management enabled"
    }
    # recommendation: off by default; stateless, no API auth guard (its API has no authentication yet), needs the token endpoint, the audience, the Product Inventory url and client id; the product-inventory policy must agree.
    grep -q '^  name: .*-recommendation$' "$tmp/tmf-platform.default.yaml" && fail "tmf-platform renders recommendation by default"
    rec_cred="--set recommendation.env.authTokenUrl=https://t.example/oauth/token --set recommendation.env.authAudience=aud"
    rec_pi="--set recommendation.env.productInventory.url=http://r-product-inventory:8080 --set recommendation.env.productInventory.clientId=rec"
    rec_on="--set recommendation.enabled=true --set product-inventory.enabled=true --set product-inventory.env.authIssuerUrl=https://t.example/ --set product-inventory.env.authAudience=aud"
    rec_np="--set product-inventory.networkPolicy.enabled=true"
    rec_pods="--set product-inventory.networkPolicy.ingress.recommendationPods=true"
    # shellcheck disable=SC2086
    {
      helm template r tmf-platform --set recommendation.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders recommendation without settings"
      helm template r tmf-platform $rec_on $rec_pi --set recommendation.env.authAudience=aud >/dev/null 2>&1 && fail "tmf-platform renders recommendation without env.authTokenUrl"
      helm template r tmf-platform $rec_on $rec_pi --set recommendation.env.authTokenUrl=https://t.example/oauth/token >/dev/null 2>&1 && fail "tmf-platform renders recommendation without env.authAudience"
      helm template r tmf-platform $rec_on $rec_cred --set recommendation.env.productInventory.clientId=rec >/dev/null 2>&1 && fail "tmf-platform renders recommendation without env.productInventory.url"
      helm template r tmf-platform $rec_on $rec_cred --set recommendation.env.productInventory.url=http://r-product-inventory:8080 >/dev/null 2>&1 && fail "tmf-platform renders recommendation without env.productInventory.clientId"
      helm template r tmf-platform $rec_on $rec_cred $rec_pi >"$tmp/umb.rec.yaml" || fail "tmf-platform does not render with recommendation on"
      grep -q '^  name: .*-recommendation$' "$tmp/umb.rec.yaml" || fail "tmf-platform recommendation on: no recommendation workload rendered"
      grep -q 'name: PRODUCT_INVENTORY_URL$' "$tmp/umb.rec.yaml" || fail "tmf-platform recommendation on: no PRODUCT_INVENTORY_URL"
      # The url needs product-inventory in this release, unless declared external.
      helm template r tmf-platform --set recommendation.enabled=true $rec_cred $rec_pi >/dev/null 2>&1 && fail "tmf-platform renders the recommendation product-inventory url with product-inventory disabled"
      helm template r tmf-platform --set recommendation.enabled=true $rec_cred $rec_pi --set recommendation.env.productInventory.external=true >/dev/null 2>&1 || fail "tmf-platform refuses an external product-inventory url"
      # The product-inventory policy must admit recommendation (recommendationPods, or ingress.from), and recommendationPods needs it wired.
      helm template r tmf-platform $rec_on $rec_cred $rec_pi $rec_np >/dev/null 2>&1 && fail "tmf-platform renders a product-inventory policy that denies recommendation"
      helm template r tmf-platform $rec_on $rec_cred $rec_pi $rec_np $rec_pods >"$tmp/umb.rec.np.yaml" || fail "tmf-platform does not render the product-inventory policy with recommendationPods"
      grep -q 'app.kubernetes.io/name: recommendation$' "$tmp/umb.rec.np.yaml" || fail "tmf-platform recommendation wired: the product-inventory policy does not admit recommendation"
      helm template r tmf-platform $rec_on $rec_cred $rec_pi $rec_np --set 'product-inventory.networkPolicy.ingress.from[0].podSelector.matchLabels.app=rec' >/dev/null 2>&1 || fail "tmf-platform refuses a product-inventory policy that admits recommendation through ingress.from"
      helm template r tmf-platform --set product-inventory.enabled=true --set product-inventory.env.authIssuerUrl=https://t.example/ --set product-inventory.env.authAudience=aud $rec_np $rec_pods >/dev/null 2>&1 && fail "tmf-platform renders recommendationPods without recommendation"
      helm template r tmf-platform --set product-inventory.enabled=true --set product-inventory.env.authIssuerUrl=https://t.example/ --set product-inventory.env.authAudience=aud $rec_np $rec_pods --set recommendation.enabled=true $rec_cred >/dev/null 2>&1 && fail "tmf-platform renders recommendationPods without the recommendation url"
      # A policy with no recommendation in the release does not matter.
      helm template r tmf-platform --set product-inventory.enabled=true --set product-inventory.env.authIssuerUrl=https://t.example/ --set product-inventory.env.authAudience=aud $rec_np >/dev/null 2>&1 || fail "tmf-platform blocks a product-inventory policy with no recommendation"
    }
    # resource-allocation: off by default; enabling it needs the auth settings (its API validates bearer tokens).
    grep -q '^  name: .*-resource-allocation$' "$tmp/tmf-platform.default.yaml" && fail "tmf-platform renders resource-allocation by default"
    helm template r tmf-platform --set resource-allocation.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders resource-allocation without settings"
    helm template r tmf-platform --set resource-allocation.enabled=true --set resource-allocation.env.authIssuerUrl=https://t.example/ >/dev/null 2>&1 && fail "tmf-platform renders resource-allocation without env.authAudience"
    helm template r tmf-platform --set resource-allocation.enabled=true --set resource-allocation.env.authAudience=aud >/dev/null 2>&1 && fail "tmf-platform renders resource-allocation without env.authIssuerUrl"
    helm template r tmf-platform --set resource-allocation.enabled=true --set resource-allocation.env.authIssuerUrl=https://t.example/ --set resource-allocation.env.authAudience=aud >"$tmp/umb.ra.yaml" || fail "tmf-platform does not render with resource-allocation on"
    grep -q '^  name: .*-resource-allocation$' "$tmp/umb.ra.yaml" || fail "tmf-platform resource-allocation on: no resource-allocation workload rendered"
    # resource-inventory: off by default; enabling it needs the auth settings (its API validates bearer tokens).
    grep -q '^  name: .*-resource-inventory$' "$tmp/tmf-platform.default.yaml" && fail "tmf-platform renders resource-inventory by default"
    helm template r tmf-platform --set resource-inventory.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders resource-inventory without settings"
    helm template r tmf-platform --set resource-inventory.enabled=true --set resource-inventory.env.authIssuerUrl=https://t.example/ >/dev/null 2>&1 && fail "tmf-platform renders resource-inventory without env.authAudience"
    helm template r tmf-platform --set resource-inventory.enabled=true --set resource-inventory.env.authAudience=aud >/dev/null 2>&1 && fail "tmf-platform renders resource-inventory without env.authIssuerUrl"
    helm template r tmf-platform --set resource-inventory.enabled=true --set resource-inventory.env.authIssuerUrl=https://t.example/ --set resource-inventory.env.authAudience=aud >"$tmp/umb.ri.yaml" || fail "tmf-platform does not render with resource-inventory on"
    grep -q '^  name: .*-resource-inventory$' "$tmp/umb.ri.yaml" || fail "tmf-platform resource-inventory on: no resource-inventory workload rendered"
    # service-activation: off by default; enabling it needs the auth settings (its API validates bearer tokens).
    grep -q '^  name: .*-service-activation$' "$tmp/tmf-platform.default.yaml" && fail "tmf-platform renders service-activation by default"
    helm template r tmf-platform --set service-activation.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders service-activation without settings"
    helm template r tmf-platform --set service-activation.enabled=true --set service-activation.env.authIssuerUrl=https://t.example/ >/dev/null 2>&1 && fail "tmf-platform renders service-activation without env.authAudience"
    helm template r tmf-platform --set service-activation.enabled=true --set service-activation.env.authAudience=aud >/dev/null 2>&1 && fail "tmf-platform renders service-activation without env.authIssuerUrl"
    helm template r tmf-platform --set service-activation.enabled=true --set service-activation.env.authIssuerUrl=https://t.example/ --set service-activation.env.authAudience=aud >"$tmp/umb.sa.yaml" || fail "tmf-platform does not render with service-activation on"
    grep -q '^  name: .*-service-activation$' "$tmp/umb.sa.yaml" || fail "tmf-platform service-activation on: no service-activation workload rendered"
    # order-decomposition: off by default, no auth guard (it serves only the probes), needs the service catalog url and the catalog's NetworkPolicy must agree with its egress.
    grep -q '^  name: .*-order-decomposition$' "$tmp/tmf-platform.default.yaml" && fail "tmf-platform renders order-decomposition by default"
    od_on="--set order-decomposition.enabled=true --set service-catalog.enabled=true"
    od_url="--set order-decomposition.env.serviceCatalogUrl=http://r-service-catalog:8080"
    od_np="--set service-catalog.networkPolicy.enabled=true"
    od_pods="--set service-catalog.networkPolicy.ingress.orderDecompositionPods=true"
    od_egress="--set order-decomposition.networkPolicy.enabled=true --set order-decomposition.networkPolicy.egress.serviceCatalog.enabled=true"
    # shellcheck disable=SC2086
    {
      helm template r tmf-platform $od_on >/dev/null 2>&1 && fail "tmf-platform renders order-decomposition without env.serviceCatalogUrl"
      helm template r tmf-platform $od_on $od_url >"$tmp/umb.od.yaml" || fail "tmf-platform does not render with order-decomposition on"
      grep -q '^  name: .*-order-decomposition$' "$tmp/umb.od.yaml" || fail "tmf-platform order-decomposition on: no order-decomposition workload rendered"
      grep -q 'name: SERVICE_CATALOG_URL$' "$tmp/umb.od.yaml" || fail "tmf-platform order-decomposition on: no SERVICE_CATALOG_URL"
      helm template r tmf-platform --set order-decomposition.enabled=true $od_url >/dev/null 2>&1 && fail "tmf-platform renders the order-decomposition url with service-catalog disabled"
      helm template r tmf-platform --set order-decomposition.enabled=true $od_url --set order-decomposition.env.serviceCatalogExternal=true >/dev/null 2>&1 || fail "tmf-platform refuses an external service catalog url"
      # The order-decomposition policy needs the catalog egress; the catalog policy needs to admit order-decomposition.
      helm template r tmf-platform $od_on $od_url --set order-decomposition.networkPolicy.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders the order-decomposition policy without the catalog egress"
      helm template r tmf-platform $od_on $od_url $od_np >/dev/null 2>&1 && fail "tmf-platform renders a catalog policy that denies order-decomposition"
      helm template r tmf-platform $od_on $od_url $od_np $od_pods $od_egress >"$tmp/umb.od.np.yaml" || fail "tmf-platform does not render the catalog and order-decomposition policies together"
      grep -q 'app.kubernetes.io/name: order-decomposition$' "$tmp/umb.od.np.yaml" || fail "tmf-platform order-decomposition wired: the catalog policy does not admit order-decomposition"
      grep -q 'app.kubernetes.io/name: service-catalog$' "$tmp/umb.od.np.yaml" || fail "tmf-platform order-decomposition wired: no egress to the service catalog"
      helm template r tmf-platform $od_np $od_pods >/dev/null 2>&1 && fail "tmf-platform renders orderDecompositionPods without order-decomposition"
      helm template r tmf-platform $od_on $od_url $od_np $od_egress --set 'service-catalog.networkPolicy.ingress.from[0].podSelector.matchLabels.app=od' >/dev/null 2>&1 || fail "tmf-platform refuses a catalog policy that admits order-decomposition through ingress.from"
      # A catalog policy with no order-decomposition in the release does not matter.
      helm template r tmf-platform --set service-catalog.enabled=true $od_np >/dev/null 2>&1 || fail "tmf-platform blocks a catalog policy with no order-decomposition"
    }
    # service-inventory: off by default; enabling it needs the auth settings (its API validates bearer tokens).
    grep -q '^  name: .*-service-inventory$' "$tmp/tmf-platform.default.yaml" && fail "tmf-platform renders service-inventory by default"
    helm template r tmf-platform --set service-inventory.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders service-inventory without settings"
    helm template r tmf-platform --set service-inventory.enabled=true --set service-inventory.env.authIssuerUrl=https://t.example/ >/dev/null 2>&1 && fail "tmf-platform renders service-inventory without env.authAudience"
    helm template r tmf-platform --set service-inventory.enabled=true --set service-inventory.env.authAudience=aud >/dev/null 2>&1 && fail "tmf-platform renders service-inventory without env.authIssuerUrl"
    helm template r tmf-platform --set service-inventory.enabled=true --set service-inventory.env.authIssuerUrl=https://t.example/ --set service-inventory.env.authAudience=aud >"$tmp/umb.si.yaml" || fail "tmf-platform does not render with service-inventory on"
    grep -q '^  name: .*-service-inventory$' "$tmp/umb.si.yaml" || fail "tmf-platform service-inventory on: no service-inventory workload rendered"
    # service-ordering: off by default; enabling it needs the auth settings (its API validates bearer tokens).
    grep -q '^  name: .*-service-ordering$' "$tmp/tmf-platform.default.yaml" && fail "tmf-platform renders service-ordering by default"
    helm template r tmf-platform --set service-ordering.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders service-ordering without settings"
    helm template r tmf-platform --set service-ordering.enabled=true --set service-ordering.env.authIssuerUrl=https://t.example/ >/dev/null 2>&1 && fail "tmf-platform renders service-ordering without env.authAudience"
    helm template r tmf-platform --set service-ordering.enabled=true --set service-ordering.env.authAudience=aud >/dev/null 2>&1 && fail "tmf-platform renders service-ordering without env.authIssuerUrl"
    helm template r tmf-platform --set service-ordering.enabled=true --set service-ordering.env.authIssuerUrl=https://t.example/ --set service-ordering.env.authAudience=aud >"$tmp/umb.so.yaml" || fail "tmf-platform does not render with service-ordering on"
    grep -q '^  name: .*-service-ordering$' "$tmp/umb.so.yaml" || fail "tmf-platform service-ordering on: no service-ordering workload rendered"
    # order-management: off by default; enabling it needs the auth settings, and a Product Inventory URL needs its credential.
    grep -q '^  name: .*order-management$' "$tmp/tmf-platform.default.yaml" && fail "tmf-platform renders order-management by default"
    helm template r tmf-platform --set order-management.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders order-management without settings"
    helm template r tmf-platform --set order-management.enabled=true --set order-management.env.authIssuerUrl=https://t.example/ >/dev/null 2>&1 && fail "tmf-platform renders order-management without env.authAudience"
    helm template r tmf-platform --set order-management.enabled=true --set order-management.env.authAudience=aud >/dev/null 2>&1 && fail "tmf-platform renders order-management without env.authIssuerUrl"
    helm template r tmf-platform --set order-management.enabled=true --set order-management.env.authIssuerUrl=https://t.example/ --set order-management.env.authAudience=aud --set order-management.env.productInventory.url=http://pi:8080 >/dev/null 2>&1 && fail "tmf-platform renders order-management with a Product Inventory URL and no credential"
    helm template r tmf-platform --set order-management.enabled=true --set order-management.env.authIssuerUrl=https://t.example/ --set order-management.env.authAudience=aud >"$tmp/umb.om.yaml" || fail "tmf-platform does not render with order-management on"
    grep -q '^  name: .*order-management$' "$tmp/umb.om.yaml" || fail "tmf-platform order-management on: no order-management workload rendered"
    # The bff url needs order-management in this release, unless declared external.
    helm template r tmf-platform --set bff.env.orderManagement.url=http://r-order-management:8080 --set bff.env.orderManagement.clientId=bff >/dev/null 2>&1 && fail "tmf-platform renders the bff order-management url with order-management disabled"
    helm template r tmf-platform --set bff.env.orderManagement.url=http://om.other:8080 --set bff.env.orderManagement.clientId=bff --set bff.env.orderManagement.external=true >/dev/null 2>&1 || fail "tmf-platform refuses an external bff order-management url"
    # The bff and the order-management NetworkPolicy must agree: bffPods needs the bff url, and the bff url needs bffPods.
    helm template r tmf-platform --set order-management.enabled=true --set order-management.env.authIssuerUrl=https://t.example/ --set order-management.env.authAudience=aud --set order-management.networkPolicy.enabled=true --set order-management.networkPolicy.ingress.bffPods=true >/dev/null 2>&1 && fail "tmf-platform renders order-management bffPods without the bff url"
    helm template r tmf-platform --set order-management.enabled=true --set order-management.env.authIssuerUrl=https://t.example/ --set order-management.env.authAudience=aud --set order-management.networkPolicy.enabled=true --set bff.env.orderManagement.url=http://r-order-management:8080 --set bff.env.orderManagement.clientId=bff >/dev/null 2>&1 && fail "tmf-platform renders the bff url with an order-management policy that denies the bff"
    helm template r tmf-platform --set order-management.enabled=true --set order-management.env.authIssuerUrl=https://t.example/ --set order-management.env.authAudience=aud --set order-management.networkPolicy.enabled=true --set order-management.networkPolicy.ingress.bffPods=true --set bff.env.orderManagement.url=http://r-order-management:8080 --set bff.env.orderManagement.clientId=bff >"$tmp/umb.om.bff.yaml" || fail "tmf-platform does not render order-management wired to the bff"
    grep -q 'name: ORDER_MANAGEMENT_URL$' "$tmp/umb.om.bff.yaml" || fail "tmf-platform order-management wired: the bff has no ORDER_MANAGEMENT_URL"
    # The bff product-inventory url needs product-inventory in this release, unless declared external.
    helm template r tmf-platform --set bff.env.productInventory.url=http://r-product-inventory:8080 --set bff.env.productInventory.clientId=bff >/dev/null 2>&1 && fail "tmf-platform renders the bff product-inventory url with product-inventory disabled"
    helm template r tmf-platform --set bff.env.productInventory.url=http://pi.other:8080 --set bff.env.productInventory.clientId=bff --set bff.env.productInventory.external=true >/dev/null 2>&1 || fail "tmf-platform refuses an external bff product-inventory url"
    # bff.env.appointment.url: needs appointment.enabled (or external=true) and the order-management url; the bff egress port must match appointment.service.port.
    A_ON="--set appointment.enabled=true --set appointment.env.authIssuerUrl=https://t.example/ --set appointment.env.authAudience=aud"
    A_BFF="--set bff.env.appointment.url=http://r-appointment:8080 --set bff.env.appointment.clientId=bff"
    O_BFF="--set bff.env.orderManagement.url=http://om.other:8080 --set bff.env.orderManagement.clientId=bff --set bff.env.orderManagement.external=true"
    # shellcheck disable=SC2086
    {
      helm template r tmf-platform $A_BFF $O_BFF >/dev/null 2>&1 && fail "tmf-platform renders the bff appointment url with appointment disabled"
      helm template r tmf-platform $A_BFF $O_BFF --set bff.env.appointment.external=true >/dev/null 2>&1 || fail "tmf-platform refuses an external bff appointment url"
      helm template r tmf-platform $A_ON $A_BFF >/dev/null 2>&1 && fail "tmf-platform renders the bff appointment url without the order-management url"
      helm template r tmf-platform $A_ON $A_BFF $O_BFF >"$tmp/umb.appt.bff.yaml" || fail "tmf-platform does not render appointment wired to the bff"
      grep -q 'name: APPOINTMENT_URL$' "$tmp/umb.appt.bff.yaml" || fail "tmf-platform appointment wired to the bff: no APPOINTMENT_URL"
      helm template r tmf-platform $A_ON $A_BFF --set 'bff.env.extra[0].name=ORDER_MANAGEMENT_URL' --set 'bff.env.extra[0].value=http://om:8080' --set 'bff.env.extra[1].name=ORDER_MANAGEMENT_CLIENT_ID' --set 'bff.env.extra[1].value=bff' >/dev/null 2>&1 || fail "tmf-platform refuses ORDER_MANAGEMENT_URL with its client id from bff.env.extra"
      helm template r tmf-platform $A_ON $A_BFF --set 'bff.env.extra[0].name=ORDER_MANAGEMENT_URL' --set 'bff.env.extra[0].value=http://om:8080' >/dev/null 2>&1 && fail "tmf-platform renders ORDER_MANAGEMENT_URL in bff.env.extra without ORDER_MANAGEMENT_CLIENT_ID"
      # env.extra ORDER_MANAGEMENT_URL next to env.orderManagement.url is a duplicate the bff chart refuses, also through the umbrella.
      helm template r tmf-platform $A_ON $A_BFF $O_BFF --set 'bff.env.extra[0].name=ORDER_MANAGEMENT_URL' --set 'bff.env.extra[0].value=http://om:8080' >/dev/null 2>&1 && fail "tmf-platform renders bff.env.extra ORDER_MANAGEMENT_URL next to bff.env.orderManagement.url"
      # The port in bff.env.appointment.url must equal appointment.service.port (absent port: 80 / 443).
      helm template r tmf-platform $A_ON $A_BFF $O_BFF --set appointment.service.port=9090 >/dev/null 2>&1 && fail "tmf-platform renders a bff appointment url port that differs from appointment.service.port"
      helm template r tmf-platform $A_ON $A_BFF $O_BFF --set bff.env.appointment.url=http://r-appointment >/dev/null 2>&1 && fail "tmf-platform renders a portless bff appointment url against appointment.service.port=8080"
      helm template r tmf-platform $A_ON $A_BFF $O_BFF --set bff.env.appointment.url=http://r-appointment --set appointment.service.port=80 >/dev/null 2>&1 || fail "tmf-platform refuses a portless bff appointment url with appointment.service.port=80"
      helm template r tmf-platform $A_ON $A_BFF $O_BFF --set bff.env.appointment.url=http://r-appointment:9090 --set appointment.service.port=9090 >/dev/null 2>&1 || fail "tmf-platform refuses a bff appointment url port equal to appointment.service.port"
      helm template r tmf-platform $A_ON $A_BFF $O_BFF --set bff.env.appointment.url=https://r-appointment --set appointment.service.port=443 >/dev/null 2>&1 || fail "tmf-platform refuses a portless https bff appointment url with appointment.service.port=443"
      helm template r tmf-platform $A_ON $A_BFF $O_BFF --set bff.env.appointment.url=https://r-appointment >/dev/null 2>&1 && fail "tmf-platform renders a portless https bff appointment url against appointment.service.port=8080"
      helm template r tmf-platform $A_ON $A_BFF $O_BFF --set bff.env.appointment.url=HTTPS://r-appointment --set appointment.service.port=443 >/dev/null 2>&1 || fail "tmf-platform refuses an upper-case portless HTTPS bff appointment url with appointment.service.port=443"
      helm template r tmf-platform $A_ON $A_BFF $O_BFF --set bff.env.appointment.url=http://u:p@r-appointment:8080 >/dev/null 2>&1 || fail "tmf-platform refuses a bff appointment url with userinfo"
      helm template r tmf-platform $A_ON $A_BFF $O_BFF --set 'bff.env.appointment.url=http://[::1]:8080' >/dev/null 2>&1 || fail "tmf-platform refuses a bracketed IPv6 bff appointment url"
      helm template r tmf-platform $A_ON $A_BFF $O_BFF --set bff.env.appointment.url=http://r-appointment:8080/a@b >/dev/null 2>&1 || fail "tmf-platform refuses a bff appointment url with an @ in the path"
      helm template r tmf-platform $A_ON $A_BFF $O_BFF --set bff.env.appointment.url=http://r-appointment:9090/a@b >/dev/null 2>&1 && fail "tmf-platform renders a bff appointment url with an @ in the path and port 9090 against appointment.service.port=8080"
      # bff egress ports: empty list and a string port.
      helm template r tmf-platform $A_ON $A_BFF $O_BFF --set bff.networkPolicy.enabled=true --set 'bff.networkPolicy.egress.appointment.ports={}' >/dev/null 2>&1 && fail "tmf-platform renders an empty bff.networkPolicy.egress.appointment.ports"
      helm template r tmf-platform $A_ON $A_BFF $O_BFF --set bff.networkPolicy.enabled=true --set-string 'bff.networkPolicy.egress.appointment.ports[0]=8080' >/dev/null 2>&1 || fail "tmf-platform refuses a string bff egress appointment port equal to appointment.service.port"
      # Appointment enabled with an empty bff url stays allowed (documented: rolled out before the bff is wired).
      helm template r tmf-platform $A_ON >/dev/null 2>&1 || fail "tmf-platform refuses appointment enabled with an empty bff url"
      helm template r tmf-platform $A_ON $A_BFF $O_BFF --set bff.networkPolicy.enabled=true --set appointment.service.port=9090 >/dev/null 2>&1 && fail "tmf-platform renders a bff egress port that differs from appointment.service.port"
      helm template r tmf-platform $A_ON $A_BFF $O_BFF --set bff.networkPolicy.enabled=true --set appointment.service.port=9090 --set 'bff.networkPolicy.egress.appointment.ports={9090}' --set bff.env.appointment.url=http://r-appointment:9090 >/dev/null 2>&1 || fail "tmf-platform refuses matching bff egress and appointment.service.port"
    }
    # The cart and the configurator NetworkPolicies must agree: cartPods needs the cart url, the url needs cartPods, the cart egress needs cartPods, cartPods needs the cart egress.
    pc_np="--set product-configurator.enabled=true --set product-configurator.networkPolicy.enabled=true"
    pc_url="--set shopping-cart.env.configuratorUrl=http://r-product-configurator:8080"
    pc_cart="--set product-configurator.networkPolicy.ingress.cartPods=true"
    # shellcheck disable=SC2086
    {
      helm template r tmf-platform $pc_np $pc_cart >/dev/null 2>&1 && fail "tmf-platform renders configurator cartPods without the cart url"
      helm template r tmf-platform $pc_np $pc_url >/dev/null 2>&1 && fail "tmf-platform renders the cart url with a configurator policy that denies the cart"
      helm template r tmf-platform $pc_np --set shopping-cart.networkPolicy.egress.configurator.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders the cart configurator egress with a configurator policy that denies the cart"
      helm template r tmf-platform $pc_np $pc_url $pc_cart --set shopping-cart.networkPolicy.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders configurator cartPods with a cart policy that blocks the egress"
      helm template r tmf-platform $pc_np $pc_url $pc_cart >"$tmp/umb.pc.cart.yaml" || fail "tmf-platform does not render the configurator wired to the cart"
      grep -q 'name: CART_CONFIGURATOR_URL$' "$tmp/umb.pc.cart.yaml" || fail "tmf-platform configurator wired: the cart has no CART_CONFIGURATOR_URL"
      helm template r tmf-platform $pc_np $pc_url $pc_cart --set shopping-cart.networkPolicy.enabled=true --set shopping-cart.networkPolicy.egress.configurator.enabled=true >"$tmp/umb.pc.cart.np.yaml" || fail "tmf-platform does not render the configurator and cart policies together"
      grep -q 'app.kubernetes.io/name: product-configurator$' "$tmp/umb.pc.cart.np.yaml" || fail "tmf-platform configurator wired: no cart egress to the configurator"
      # ingress.from admits the cart as cartPods does (a cart of another namespace); the same agreement rules apply.
      pc_from="--set product-configurator.networkPolicy.ingress.from[0].podSelector.matchLabels.app=cart"
      helm template r tmf-platform $pc_np $pc_url $pc_from >"$tmp/umb.pc.from.yaml" 2>&1 || fail "tmf-platform refuses the cart url with a configurator policy that admits the cart through ingress.from"
      helm template r tmf-platform $pc_np --set shopping-cart.networkPolicy.egress.configurator.enabled=true $pc_from >/dev/null 2>&1 || fail "tmf-platform refuses the cart configurator egress with a configurator policy that admits the cart through ingress.from"
      helm template r tmf-platform $pc_np $pc_url $pc_from --set shopping-cart.networkPolicy.enabled=true >/dev/null 2>&1 && fail "tmf-platform renders configurator ingress.from with a cart policy that blocks the egress"
      helm template r tmf-platform $pc_np $pc_url $pc_from --set shopping-cart.networkPolicy.enabled=true --set shopping-cart.networkPolicy.egress.configurator.enabled=true >/dev/null 2>&1 || fail "tmf-platform refuses ingress.from with the cart egress to the configurator"
      # An external configurator (not rendered by this release) is not blocked by a policy that is not rendered.
      helm template r tmf-platform --set product-configurator.networkPolicy.enabled=true $pc_url >/dev/null 2>&1 || fail "tmf-platform blocks a cart url for an external configurator because of an unrendered configurator policy"
    }
    : >"$tmp/flags.yaml"
    for s in */; do
      s=${s%/}; [ "$s" = tmf-platform ] && continue
      # mock-gis answers the same query as geo-address (enabled below), and the umbrella refuses both; mock-gis is still rendered on its own.
      [ "$s" = mock-gis ] && continue
      # order-decomposition and service-catalog name each other in their policies (the umbrella refuses a mismatch).
      np='{enabled: true}'
      [ "$s" = order-decomposition ] && np='{enabled: true, egress: {serviceCatalog: {enabled: true}}}'
      [ "$s" = service-catalog ] && np='{enabled: true, ingress: {orderDecompositionPods: true}}'
      # product-inventory admits recommendation, which calls it (the umbrella refuses a policy that denies the caller).
      [ "$s" = product-inventory ] && np='{enabled: true, ingress: {recommendationPods: true}}'
      { echo "$s:"; echo "  enabled: true"; echo "  networkPolicy: $np"
        case "$noscale" in *" $s "*) ;; *) echo "  autoscaling: {enabled: true}" ;; esac
        # The bff may only autoscale with every replica receiving every event.
        [ "$s" = bff ] && echo "  env: {eventsQueueMode: exclusive}"
        # The authenticated APIs (appointment, assurance, customer-engagement): the umbrella refuses to render them without an issuer and audience.
        [ "$s" = customer-engagement ] && echo "  env: {authIssuerUrl: 'https://tenant.example.auth0.com/', authAudience: 'https://api.example.com'}"
        [ "$s" = assurance ] && echo "  env: {authIssuerUrl: 'https://tenant.example.auth0.com/', authAudience: 'https://api.example.com'}"
        # geo-address: the umbrella refuses it without the id key secret.
        [ "$s" = geo-address ] && echo "  env: {idKey: {secretKey: GEO_ADDRESS_ID_KEY}}"
        # billing-invoicing: the umbrella refuses it without an issuer, an audience and the rating URL.
        [ "$s" = billing-invoicing ] && echo "  env: {ratingUrl: 'http://rating:8080', accountPaymentUrl: 'http://account-payment:8080', authIssuerUrl: 'https://tenant.example.auth0.com/', authAudience: 'https://api.example.com', rating: {tokenUrl: 'https://tenant.example.auth0.com/oauth/token', clientId: bill}, accountPayment: {clientId: coll}}"
        # account-payment: the umbrella refuses it without an issuer and an audience (the operator's refund route).
        [ "$s" = account-payment ] && echo "  env: {authIssuerUrl: 'https://tenant.example.auth0.com/', authAudience: 'https://api.example.com'}"
        # rating: the umbrella refuses it without an issuer and an audience.
        [ "$s" = rating ] && echo "  env: {authIssuerUrl: 'https://tenant.example.auth0.com/', authAudience: 'https://api.example.com'}"
        # product-inventory: the umbrella refuses it without an issuer and an audience.
        [ "$s" = product-inventory ] && echo "  env: {authIssuerUrl: 'https://tenant.example.auth0.com/', authAudience: 'https://api.example.com'}"
        # resource-allocation: the umbrella refuses it without an issuer and an audience.
        [ "$s" = resource-allocation ] && echo "  env: {authIssuerUrl: 'https://tenant.example.auth0.com/', authAudience: 'https://api.example.com'}"
        # service-activation: the umbrella refuses it without an issuer and an audience.
        [ "$s" = service-activation ] && echo "  env: {authIssuerUrl: 'https://tenant.example.auth0.com/', authAudience: 'https://api.example.com'}"
        # order-decomposition: the umbrella refuses it without the service catalog url.
        [ "$s" = order-decomposition ] && echo "  env: {serviceCatalogUrl: 'http://r-service-catalog:8080'}"
        # recommendation: the umbrella refuses it without the token endpoint, the audience and the Product Inventory url and client id.
        [ "$s" = recommendation ] && echo "  env: {authTokenUrl: 'https://tenant.example.auth0.com/oauth/token', authAudience: 'https://api.example.com', productInventory: {url: 'http://r-product-inventory:8080', clientId: rec}}"
        # resource-inventory: the umbrella refuses it without an issuer and an audience.
        [ "$s" = resource-inventory ] && echo "  env: {authIssuerUrl: 'https://tenant.example.auth0.com/', authAudience: 'https://api.example.com'}"
        # service-inventory: the umbrella refuses it without an issuer and an audience.
        [ "$s" = service-inventory ] && echo "  env: {authIssuerUrl: 'https://tenant.example.auth0.com/', authAudience: 'https://api.example.com'}"
        # service-ordering: the umbrella refuses it without an issuer and an audience.
        [ "$s" = service-ordering ] && echo "  env: {authIssuerUrl: 'https://tenant.example.auth0.com/', authAudience: 'https://api.example.com'}"
        # order-management: the umbrella refuses it without an issuer and an audience.
        [ "$s" = order-management ] && echo "  env: {authIssuerUrl: 'https://tenant.example.auth0.com/', authAudience: 'https://api.example.com'}"
        [ "$s" = appointment ] && echo "  env: {authIssuerUrl: 'https://tenant.example.auth0.com/', authAudience: 'https://api.example.com'}"
        case "$mocks" in *" $s "*) ;; *) echo "  podDisruptionBudget: {enabled: true}" ;; esac
      } >>"$tmp/flags.yaml"
    done
    args=(-f "$tmp/flags.yaml")
  else
    printf 'networkPolicy: {enabled: true}\n' >"$tmp/flags.yaml"
    case "$noscale" in *" $c "*) ;; *) printf 'autoscaling: {enabled: true}\n' >>"$tmp/flags.yaml" ;; esac
    [ "$c" = bff ] && printf 'env: {eventsQueueMode: exclusive}\n' >>"$tmp/flags.yaml"
    [ "$c" = account-payment ] && printf "env: {authIssuerUrl: 'https://t.example/', authAudience: aud}\n" >>"$tmp/flags.yaml"
    case "$mocks" in *" $c "*) ;; *) printf 'podDisruptionBudget: {enabled: true}\n' >>"$tmp/flags.yaml" ;; esac
    args=(-f "$tmp/flags.yaml")
  fi
  helm template r "$c" "${args[@]}" >"$tmp/$c.all.yaml" || fail "helm template $c (flags on)"
  [ "$(count NetworkPolicy "$tmp/$c.all.yaml")" -ge 1 ] || fail "$c: networkPolicy.enabled renders no NetworkPolicy"
  if [ "$c" = tmf-platform ]; then
    # The umbrella renders exactly one HPA / PDB per subchart its flags file switches them on for
    # (the flags are written per subchart above, so the expected counts come from that file).
    want_hpa=$(grep -c 'autoscaling: {enabled: true}' "$tmp/flags.yaml" || true)
    want_pdb=$(grep -c 'podDisruptionBudget: {enabled: true}' "$tmp/flags.yaml" || true)
    if [ "$want_hpa" -eq 0 ] || [ "$want_pdb" -eq 0 ]; then fail "tmf-platform flags enable no HPA/PDB (the count check would pass vacuously)"; fi
    [ "$(count HorizontalPodAutoscaler "$tmp/tmf-platform.all.yaml")" = "$want_hpa" ] || fail "tmf-platform: expected $want_hpa HPAs, rendered $(count HorizontalPodAutoscaler "$tmp/tmf-platform.all.yaml")"
    [ "$(count PodDisruptionBudget "$tmp/tmf-platform.all.yaml")" = "$want_pdb" ] || fail "tmf-platform: expected $want_pdb PDBs, rendered $(count PodDisruptionBudget "$tmp/tmf-platform.all.yaml")"
  fi
  if [ "$c" != tmf-platform ]; then
    case "$mocks" in
      *" $c "*) ;;
      *) [ "$(count PodDisruptionBudget "$tmp/$c.all.yaml")" = 1 ] || fail "$c: no PDB" ;;
    esac
    case "$noscale" in
      *" $c "*) [ "$(count HorizontalPodAutoscaler "$tmp/$c.all.yaml")" = 0 ] || fail "$c renders an HPA" ;;
      *) [ "$(count HorizontalPodAutoscaler "$tmp/$c.all.yaml")" = 1 ] || fail "$c: no HPA"
         grep -q '^  replicas:' "$tmp/$c.all.yaml" && fail "$c: Deployment keeps replicas while the HPA is on"
         # An HPA with neither target renders no metrics (Kubernetes then silently defaults to 80% CPU): refuse it.
         # Assert the guard's own message, so an unrelated render failure cannot pass this case.
         if helm template r "$c" "${args[@]}" --set autoscaling.targetCPUUtilizationPercentage=null --set autoscaling.targetMemoryUtilizationPercentage=null >"$tmp/$c.null.out" 2>&1; then fail "$c: renders an HPA with null CPU and memory targets"; fi
         grep -q 'autoscaling.enabled needs' "$tmp/$c.null.out" || fail "$c: the both-null HPA render fails without the guard message ($(head -c 200 "$tmp/$c.null.out"))"
         helm template r "$c" "${args[@]}" --set autoscaling.targetCPUUtilizationPercentage=null --set autoscaling.targetMemoryUtilizationPercentage=70 >/dev/null 2>&1 || fail "$c: refuses an HPA with a memory target only"
         helm template r "$c" "${args[@]}" --set autoscaling.targetCPUUtilizationPercentage=60 --set autoscaling.targetMemoryUtilizationPercentage=null >/dev/null 2>&1 || fail "$c: refuses an HPA with a CPU target only" ;;
    esac
    if [ "$c" = assurance ]; then
      # No ingress peer by default: the policy denies all ingress, and an operator peer opens only service.port.
      grep -q '^  ingress:' "$tmp/assurance.all.yaml" && fail "assurance networkPolicy admits ingress by default"
      helm template r assurance --set networkPolicy.enabled=true --set 'networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >"$tmp/assurance.from.yaml" || fail "assurance networkPolicy.ingress.from does not render"
      grep -q '^  ingress:' "$tmp/assurance.from.yaml" || fail "assurance networkPolicy.ingress.from renders no ingress rule"
      grep -q 'name: AUTH_ISSUER_URL$' "$tmp/assurance.default.yaml" && fail "assurance default renders AUTH_ISSUER_URL"
      helm template r assurance --set env.authIssuerUrl=https://t.example/ --set env.authAudience=aud --set env.slaRules='major/*=2h' --set env.slaInterval=1m >"$tmp/assurance.auth.yaml" || fail "assurance auth settings do not render"
      [ "$(env_value "$tmp/assurance.auth.yaml" AUTH_ISSUER_URL)" = https://t.example/ ] || fail "assurance env.authIssuerUrl not rendered as AUTH_ISSUER_URL"
      [ "$(env_value "$tmp/assurance.auth.yaml" AUTH_AUDIENCE)" = aud ] || fail "assurance env.authAudience not rendered as AUTH_AUDIENCE"
      [ "$(env_value "$tmp/assurance.auth.yaml" ASSURANCE_SLA_RULES)" = 'major/*=2h' ] || fail "assurance env.slaRules not rendered"
      [ "$(env_value "$tmp/assurance.auth.yaml" ASSURANCE_SLA_INTERVAL)" = 1m ] || fail "assurance env.slaInterval not rendered"
      [ "$(env_value "$tmp/assurance.default.yaml" ASSURANCE_OUTBOX_RETENTION)" = 168h ] || fail "assurance env.outboxRetention not rendered"
    fi
    if [ "$c" = customer-engagement ]; then
      # No ingress peer by default (the BFF peer is opt-in: bffPods); a peer opens only service.port.
      grep -q '^  ingress:' "$tmp/customer-engagement.all.yaml" && fail "customer-engagement networkPolicy admits ingress by default"
      helm template r customer-engagement --set networkPolicy.enabled=true --set networkPolicy.ingress.bffPods=true >"$tmp/ce.bff.yaml" || fail "customer-engagement networkPolicy.ingress.bffPods does not render"
      grep -q '^  ingress:' "$tmp/ce.bff.yaml" || fail "customer-engagement bffPods renders no ingress rule"
      grep -q 'app.kubernetes.io/name: bff$' "$tmp/ce.bff.yaml" || fail "customer-engagement bffPods does not select the bff pods"
      helm template r customer-engagement --set networkPolicy.enabled=true --set 'networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >"$tmp/ce.from.yaml" || fail "customer-engagement networkPolicy.ingress.from does not render"
      grep -q '^  ingress:' "$tmp/ce.from.yaml" || fail "customer-engagement networkPolicy.ingress.from renders no ingress rule"
      for v in AUTH_ISSUER_URL CUSTOMER_ID_CLAIM_KEY LOYALTY_POINTS_EXPIRY_DAYS LOYALTY_POINT_VALUE LOYALTY_REDEEM_MAX_SHARE; do
        grep -q "name: $v\$" "$tmp/customer-engagement.default.yaml" && fail "customer-engagement default renders $v"
      done
      helm template r customer-engagement --set env.authIssuerUrl=https://t.example/ --set env.authAudience=aud --set env.customerIdClaimKey=https://c.example/cid --set env.loyalty.pointsExpiryDays=365 --set env.loyalty.pointValue=0.02 --set env.loyalty.redeemMaxShare=0.25 >"$tmp/customer-engagement.auth.yaml" || fail "customer-engagement settings do not render"
      [ "$(env_value "$tmp/customer-engagement.auth.yaml" AUTH_ISSUER_URL)" = https://t.example/ ] || fail "customer-engagement env.authIssuerUrl not rendered as AUTH_ISSUER_URL"
      [ "$(env_value "$tmp/customer-engagement.auth.yaml" AUTH_AUDIENCE)" = aud ] || fail "customer-engagement env.authAudience not rendered as AUTH_AUDIENCE"
      [ "$(env_value "$tmp/customer-engagement.auth.yaml" CUSTOMER_ID_CLAIM_KEY)" = https://c.example/cid ] || fail "customer-engagement env.customerIdClaimKey not rendered"
      [ "$(env_value "$tmp/customer-engagement.auth.yaml" LOYALTY_POINTS_EXPIRY_DAYS)" = 365 ] || fail "customer-engagement env.loyalty.pointsExpiryDays not rendered"
      [ "$(env_value "$tmp/customer-engagement.auth.yaml" LOYALTY_POINT_VALUE)" = 0.02 ] || fail "customer-engagement env.loyalty.pointValue not rendered"
      [ "$(env_value "$tmp/customer-engagement.auth.yaml" LOYALTY_REDEEM_MAX_SHARE)" = 0.25 ] || fail "customer-engagement env.loyalty.redeemMaxShare not rendered"
    fi
    if [ "$c" = product-configurator ]; then
      # No ingress peer by default (the cart peer is opt-in: cartPods); a peer opens only service.port.
      grep -q '^  ingress:' "$tmp/product-configurator.all.yaml" && fail "product-configurator networkPolicy admits ingress by default"
      helm template r product-configurator --set networkPolicy.enabled=true --set networkPolicy.ingress.cartPods=true >"$tmp/pc.cart.yaml" || fail "product-configurator networkPolicy.ingress.cartPods does not render"
      grep -q '^  ingress:' "$tmp/pc.cart.yaml" || fail "product-configurator cartPods renders no ingress rule"
      grep -q 'app.kubernetes.io/name: shopping-cart$' "$tmp/pc.cart.yaml" || fail "product-configurator cartPods does not select the shopping-cart pods"
      grep -q 'app.kubernetes.io/instance: r$' "$tmp/pc.cart.yaml" || fail "product-configurator cartPods selector is not scoped to the release (app.kubernetes.io/instance)"
      helm template r product-configurator --set networkPolicy.enabled=true --set 'networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >"$tmp/pc.from.yaml" || fail "product-configurator networkPolicy.ingress.from does not render"
      grep -q '^  ingress:' "$tmp/pc.from.yaml" || fail "product-configurator networkPolicy.ingress.from renders no ingress rule"
      # The service reads DB_URL, RABBITMQ_URL, HTTP_PORT and the DB_* pool only: no auth env.
      grep -q 'name: AUTH_' "$tmp/product-configurator.default.yaml" && fail "product-configurator default renders AUTH_* env"
      grep -q 'key: CONFIGURATOR_DB_URL$' < <(grep -A5 'name: DB_URL$' "$tmp/product-configurator.default.yaml") || fail "product-configurator DB_URL is not from CONFIGURATOR_DB_URL"
    fi
    if [ "$c" = shopping-cart ]; then
      # The configurator: off by default (no env, no egress); the url is a plain env value; egress is opt-in and follows the release.
      grep -q 'name: CART_CONFIGURATOR_URL' "$tmp/shopping-cart.default.yaml" && fail "shopping-cart default renders CART_CONFIGURATOR_URL"
      helm template r shopping-cart --set env.configuratorUrl=http://r-product-configurator:8080 >"$tmp/cart.pc.yaml" || fail "shopping-cart env.configuratorUrl does not render"
      [ "$(env_value "$tmp/cart.pc.yaml" CART_CONFIGURATOR_URL)" = http://r-product-configurator:8080 ] || fail "shopping-cart env.configuratorUrl not rendered as CART_CONFIGURATOR_URL"
      helm template r shopping-cart --set env.configuratorUrl=http://x:8080 --set 'env.extra[0].name=CART_CONFIGURATOR_URL' --set 'env.extra[0].value=http://y' >/dev/null 2>&1 && fail "shopping-cart renders env.extra CART_CONFIGURATOR_URL next to env.configuratorUrl"
      helm template r shopping-cart --set 'env.extra[0].name=CART_CONFIGURATOR_URL' --set 'env.extra[0].value=http://y' >/dev/null 2>&1 || fail "shopping-cart refuses env.extra CART_CONFIGURATOR_URL without env.configuratorUrl"
      grep -q 'app.kubernetes.io/name: product-configurator$' "$tmp/shopping-cart.all.yaml" && fail "shopping-cart networkPolicy has egress to product-configurator by default"
      helm template r shopping-cart --set networkPolicy.enabled=true --set env.configuratorUrl=http://x:8080 >"$tmp/cart.pc.np0.yaml" || fail "shopping-cart networkPolicy with a configurator url does not render"
      grep -q 'app.kubernetes.io/name: product-configurator$' "$tmp/cart.pc.np0.yaml" && fail "shopping-cart renders configurator egress without egress.configurator.enabled"
      helm template r shopping-cart --set networkPolicy.enabled=true --set networkPolicy.egress.configurator.enabled=true >"$tmp/cart.pc.np.yaml" || fail "shopping-cart networkPolicy.egress.configurator does not render"
      grep -q 'app.kubernetes.io/name: product-configurator$' "$tmp/cart.pc.np.yaml" || fail "shopping-cart configurator egress does not select the product-configurator pods"
      grep -q 'app.kubernetes.io/instance: r$' "$tmp/cart.pc.np.yaml" || fail "shopping-cart configurator egress is not scoped to the release (app.kubernetes.io/instance)"
      grep -q 'port: 8080$' < <(grep -A12 'app.kubernetes.io/name: product-configurator$' "$tmp/cart.pc.np.yaml") || fail "shopping-cart configurator egress lacks port 8080"
    fi
    if [ "$c" = account-payment ]; then
      helm template r account-payment --set env.authIssuerUrl=https://t.example/ --set env.authAudience=aud >"$tmp/ap.auth.yaml" || fail "account-payment auth settings do not render"
      [ "$(env_value "$tmp/ap.auth.yaml" AUTH_ISSUER_URL)" = https://t.example/ ] || fail "account-payment env.authIssuerUrl not rendered as AUTH_ISSUER_URL"
      [ "$(env_value "$tmp/ap.auth.yaml" AUTH_AUDIENCE)" = aud ] || fail "account-payment env.authAudience not rendered as AUTH_AUDIENCE"
      # Standalone, the chart refuses to render without them: the pod would exit at start (the service
      # refuses to start without a token issuer and audience), so it never gets that far.
      helm template r account-payment >/dev/null 2>&1 && fail "account-payment renders without env.authIssuerUrl and env.authAudience"
      helm template r account-payment --set env.authIssuerUrl=https://t.example/ >/dev/null 2>&1 && fail "account-payment renders without env.authAudience"
      helm template r account-payment --set env.authAudience=aud >/dev/null 2>&1 && fail "account-payment renders without env.authIssuerUrl"
      refusal=$(helm template r account-payment 2>&1 || true)
      case "$refusal" in *"env.authIssuerUrl is required"*) ;; *) fail "account-payment refusal does not name env.authIssuerUrl" ;; esac
      refusal=$(helm template r account-payment --set env.authIssuerUrl=https://t.example/ 2>&1 || true)
      case "$refusal" in *"env.authAudience is required"*) ;; *) fail "account-payment refusal does not name env.authAudience" ;; esac
      grep -q "port: 443\$" "$tmp/account-payment.all.yaml" || fail "account-payment networkPolicy egress lacks the issuer's port 443"
      [ "$(env_value "$tmp/ap.auth.yaml" ACCOUNT_PAYMENT_OUTBOX_RETENTION)" = 168h ] || fail "account-payment env.outboxRetention not rendered as ACCOUNT_PAYMENT_OUTBOX_RETENTION (168h)"
      helm template r account-payment --set env.authIssuerUrl=https://t.example/ --set env.authAudience=aud --set env.outboxRetention=24h >"$tmp/ap.ret.yaml" || fail "account-payment env.outboxRetention does not render"
      [ "$(env_value "$tmp/ap.ret.yaml" ACCOUNT_PAYMENT_OUTBOX_RETENTION)" = 24h ] || fail "account-payment env.outboxRetention override not rendered"
    fi
    if [ "$c" = billing-invoicing ]; then
      # No ingress peer by default (no in-cluster HTTP caller yet); a peer opens only service.port.
      grep -q '^  ingress:' "$tmp/billing-invoicing.all.yaml" && fail "billing-invoicing networkPolicy admits ingress by default"
      helm template r billing-invoicing --set networkPolicy.enabled=true --set 'networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >"$tmp/bi.from.yaml" || fail "billing-invoicing networkPolicy.ingress.from does not render"
      grep -q '^  ingress:' "$tmp/bi.from.yaml" || fail "billing-invoicing networkPolicy.ingress.from renders no ingress rule"
      # Egress: the broker (5672/5671), rating and the issuer's JWKS (443) next to DNS and Postgres.
      for p in 8080 443 5432 5672 5671; do grep -q "port: $p\$" "$tmp/billing-invoicing.all.yaml" || fail "billing-invoicing networkPolicy egress lacks port $p"; done
      # No setting is rendered until named (RABBITMQ_URL and the outbox retention always are).
      for v in RATING_URL AUTH_ISSUER_URL AUTH_AUDIENCE CUSTOMER_ID_CLAIM_KEY APP_ENV; do
        grep -q "name: $v\$" "$tmp/billing-invoicing.default.yaml" && fail "billing-invoicing default renders $v"
      done
      for v in AUTH_TOKEN_URL RATING_CLIENT_ID RATING_CLIENT_SECRET ACCOUNT_PAYMENT_CLIENT_ID ACCOUNT_PAYMENT_CLIENT_SECRET BILL_COLLECTION_INTERVAL; do
        grep -q "name: $v\$" "$tmp/billing-invoicing.default.yaml" && fail "billing-invoicing default renders $v"
      done
      helm template r billing-invoicing --set env.rating.tokenUrl=https://t.example/oauth/token --set env.rating.clientId=bill >"$tmp/bi.rating.yaml" || fail "billing-invoicing env.rating does not render"
      [ "$(env_value "$tmp/bi.rating.yaml" AUTH_TOKEN_URL)" = https://t.example/oauth/token ] || fail "billing-invoicing env.rating.tokenUrl not rendered as AUTH_TOKEN_URL"
      [ "$(env_value "$tmp/bi.rating.yaml" RATING_CLIENT_ID)" = bill ] || fail "billing-invoicing env.rating.clientId not rendered as RATING_CLIENT_ID"
      grep -q 'key: RATING_CLIENT_SECRET$' < <(grep -A5 'name: RATING_CLIENT_SECRET$' "$tmp/bi.rating.yaml") || fail "billing-invoicing RATING_CLIENT_SECRET is not a secretKeyRef to RATING_CLIENT_SECRET"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: RATING_CLIENT_SECRET$' "$tmp/bi.rating.yaml") || fail "billing-invoicing RATING_CLIENT_SECRET is not a secretKeyRef"
      # Collection is off by default and says so in the manifest; only an explicit true turns it on.
      [ "$(env_value "$tmp/billing-invoicing.default.yaml" BILL_COLLECTION_ENABLED)" = false ] || fail "billing-invoicing does not render BILL_COLLECTION_ENABLED=false by default"
      helm template r billing-invoicing --set env.collectionEnabled=true >"$tmp/bi.enabled.yaml" || fail "billing-invoicing env.collectionEnabled does not render"
      [ "$(env_value "$tmp/bi.enabled.yaml" BILL_COLLECTION_ENABLED)" = true ] || fail "billing-invoicing env.collectionEnabled=true not rendered as BILL_COLLECTION_ENABLED=true"
      helm template r billing-invoicing --set env.accountPayment.clientId=coll --set env.accountPayment.secretName=coll-secret --set env.accountPayment.clientSecretKey=K --set env.collectionInterval=30s >"$tmp/bi.collect.yaml" || fail "billing-invoicing env.accountPayment does not render"
      [ "$(env_value "$tmp/bi.collect.yaml" ACCOUNT_PAYMENT_CLIENT_ID)" = coll ] || fail "billing-invoicing env.accountPayment.clientId not rendered as ACCOUNT_PAYMENT_CLIENT_ID"
      [ "$(env_value "$tmp/bi.collect.yaml" BILL_COLLECTION_INTERVAL)" = 30s ] || fail "billing-invoicing env.collectionInterval not rendered as BILL_COLLECTION_INTERVAL"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: ACCOUNT_PAYMENT_CLIENT_SECRET$' "$tmp/bi.collect.yaml") || fail "billing-invoicing ACCOUNT_PAYMENT_CLIENT_SECRET is not a secretKeyRef"
      grep -q 'key: K$' < <(grep -A5 'name: ACCOUNT_PAYMENT_CLIENT_SECRET$' "$tmp/bi.collect.yaml") || fail "billing-invoicing ACCOUNT_PAYMENT_CLIENT_SECRET does not use env.accountPayment.clientSecretKey"
      grep -q 'name: coll-secret$' < <(grep -A5 'name: ACCOUNT_PAYMENT_CLIENT_SECRET$' "$tmp/bi.collect.yaml") || fail "billing-invoicing ACCOUNT_PAYMENT_CLIENT_SECRET does not use env.accountPayment.secretName"
      # Order Management (the saga backfill): optional, URL and client id together with the token URL and audience.
      for v in ORDER_MANAGEMENT_URL ORDER_MANAGEMENT_CLIENT_ID ORDER_MANAGEMENT_CLIENT_SECRET; do
        grep -q "name: $v\$" "$tmp/billing-invoicing.default.yaml" && fail "billing-invoicing default renders $v"
      done
      bi_om="--set env.orderManagementUrl=http://order-management:8080 --set env.orderManagement.clientId=om --set env.rating.tokenUrl=https://t.example/oauth/token --set env.authAudience=aud"
      # shellcheck disable=SC2086
      helm template r billing-invoicing $bi_om --set env.orderManagement.secretName=om-secret --set env.orderManagement.clientSecretKey=K --set networkPolicy.enabled=true >"$tmp/bi.om.yaml" || fail "billing-invoicing env.orderManagement does not render"
      [ "$(env_value "$tmp/bi.om.yaml" ORDER_MANAGEMENT_URL)" = http://order-management:8080 ] || fail "billing-invoicing env.orderManagementUrl not rendered as ORDER_MANAGEMENT_URL"
      [ "$(env_value "$tmp/bi.om.yaml" ORDER_MANAGEMENT_CLIENT_ID)" = om ] || fail "billing-invoicing env.orderManagement.clientId not rendered as ORDER_MANAGEMENT_CLIENT_ID"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: ORDER_MANAGEMENT_CLIENT_SECRET$' "$tmp/bi.om.yaml") || fail "billing-invoicing ORDER_MANAGEMENT_CLIENT_SECRET is not a secretKeyRef"
      grep -q 'name: om-secret$' < <(grep -A5 'name: ORDER_MANAGEMENT_CLIENT_SECRET$' "$tmp/bi.om.yaml") || fail "billing-invoicing ORDER_MANAGEMENT_CLIENT_SECRET does not use env.orderManagement.secretName"
      grep -q 'key: K$' < <(grep -A5 'name: ORDER_MANAGEMENT_CLIENT_SECRET$' "$tmp/bi.om.yaml") || fail "billing-invoicing ORDER_MANAGEMENT_CLIENT_SECRET does not use env.orderManagement.clientSecretKey"
      [ "$(grep -c 'port: 8080$' "$tmp/bi.om.yaml")" -ge 4 ] || fail "billing-invoicing networkPolicy has no egress rule for order management"
      # shellcheck disable=SC2086
      helm template r billing-invoicing $bi_om --set networkPolicy.enabled=true >"$tmp/bi.om.np.yaml" || fail "billing-invoicing env.orderManagement does not render with the networkPolicy"
      [ "$(grep -c 'port: 8080$' "$tmp/bi.om.np.yaml")" -gt "$(grep -c 'port: 8080$' "$tmp/billing-invoicing.all.yaml")" ] || fail "billing-invoicing networkPolicy egress does not grow with env.orderManagementUrl"
      helm template r billing-invoicing --set env.orderManagementUrl=http://order-management:8080 --set env.rating.tokenUrl=https://t.example/oauth/token --set env.authAudience=aud >/dev/null 2>&1 && fail "billing-invoicing renders env.orderManagementUrl without env.orderManagement.clientId"
      helm template r billing-invoicing --set env.orderManagement.clientId=om --set env.rating.tokenUrl=https://t.example/oauth/token --set env.authAudience=aud >/dev/null 2>&1 && fail "billing-invoicing renders env.orderManagement.clientId without env.orderManagementUrl"
      helm template r billing-invoicing --set env.orderManagementUrl=http://order-management:8080 --set env.orderManagement.clientId=om --set env.authAudience=aud >/dev/null 2>&1 && fail "billing-invoicing renders env.orderManagementUrl without env.rating.tokenUrl"
      helm template r billing-invoicing --set env.orderManagementUrl=http://order-management:8080 --set env.orderManagement.clientId=om --set env.rating.tokenUrl=https://t.example/oauth/token >/dev/null 2>&1 && fail "billing-invoicing renders env.orderManagementUrl without env.authAudience"
      grep -q 'key: BILLING_INVOICING_DB_URL$' < <(grep -A5 'name: DB_URL$' "$tmp/billing-invoicing.default.yaml") || fail "billing-invoicing DB_URL is not from BILLING_INVOICING_DB_URL"
      grep -q 'key: RABBITMQ_URL$' < <(grep -A5 'name: RABBITMQ_URL$' "$tmp/billing-invoicing.default.yaml") || fail "billing-invoicing RABBITMQ_URL is not from the RABBITMQ_URL secret key"
      [ "$(env_value "$tmp/billing-invoicing.default.yaml" BILLING_INVOICING_OUTBOX_RETENTION)" = 168h ] || fail "billing-invoicing env.outboxRetention not rendered as BILLING_INVOICING_OUTBOX_RETENTION (168h)"
      helm template r billing-invoicing --set env.outboxRetention=24h >"$tmp/bi.ret.yaml" || fail "billing-invoicing env.outboxRetention does not render"
      [ "$(env_value "$tmp/bi.ret.yaml" BILLING_INVOICING_OUTBOX_RETENTION)" = 24h ] || fail "billing-invoicing env.outboxRetention override not rendered"
      helm template r billing-invoicing --set env.ratingUrl=http://rating:8080 --set env.accountPaymentUrl=http://account-payment:8080 --set env.authIssuerUrl=https://t.example/ --set env.authAudience=aud --set env.customerIdClaimKey=https://c.example/cid --set env.appEnv=production >"$tmp/billing-invoicing.auth.yaml" || fail "billing-invoicing settings do not render"
      [ "$(env_value "$tmp/billing-invoicing.auth.yaml" RATING_URL)" = http://rating:8080 ] || fail "billing-invoicing env.ratingUrl not rendered as RATING_URL"
      [ "$(env_value "$tmp/billing-invoicing.auth.yaml" ACCOUNT_PAYMENT_URL)" = http://account-payment:8080 ] || fail "billing-invoicing env.accountPaymentUrl not rendered as ACCOUNT_PAYMENT_URL"
      [ "$(env_value "$tmp/billing-invoicing.auth.yaml" AUTH_ISSUER_URL)" = https://t.example/ ] || fail "billing-invoicing env.authIssuerUrl not rendered as AUTH_ISSUER_URL"
      [ "$(env_value "$tmp/billing-invoicing.auth.yaml" AUTH_AUDIENCE)" = aud ] || fail "billing-invoicing env.authAudience not rendered as AUTH_AUDIENCE"
      [ "$(env_value "$tmp/billing-invoicing.auth.yaml" CUSTOMER_ID_CLAIM_KEY)" = https://c.example/cid ] || fail "billing-invoicing env.customerIdClaimKey not rendered"
      [ "$(env_value "$tmp/billing-invoicing.auth.yaml" APP_ENV)" = production ] || fail "billing-invoicing env.appEnv not rendered as APP_ENV"
    fi
    if [ "$c" = agreement ]; then
      # No ingress by default; a peer under ingress.from opens only service.port.
      grep -q '^  ingress:' "$tmp/agreement.all.yaml" && fail "agreement networkPolicy admits ingress by default"
      helm template r agreement --set networkPolicy.enabled=true --set 'networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >"$tmp/agreement.from.yaml" || fail "agreement networkPolicy.ingress.from does not render"
      grep -q '^  ingress:' "$tmp/agreement.from.yaml" || fail "agreement networkPolicy.ingress.from renders no ingress rule"
      # Egress: DNS, Postgres and the broker only; the service calls nobody.
      for p in 5432 5672 5671; do grep -q "port: $p\$" "$tmp/agreement.all.yaml" || fail "agreement networkPolicy egress lacks port $p"; done
      grep -q 'port: 443$' "$tmp/agreement.all.yaml" && fail "agreement networkPolicy egress opens 443 (no token issuer to reach)"
      # The service reads no auth setting, calls no service and has no outbox.
      for v in AUTH_ISSUER_URL AUTH_AUDIENCE CUSTOMER_ID_CLAIM_KEY APP_ENV ORDER_MANAGEMENT_URL RECONCILE_INTERVAL PENDING_ORDER_TTL; do
        grep -q "name: $v\$" "$tmp/agreement.default.yaml" && fail "agreement default renders $v"
      done
      grep -q 'OUTBOX_RETENTION' "$tmp/agreement.default.yaml" && fail "agreement default renders an outbox retention (the service has no outbox)"
      [ "$(env_value "$tmp/agreement.default.yaml" AGREEMENT_VALIDITY)" = 720h ] || fail "agreement default AGREEMENT_VALIDITY is not 720h"
      grep -q 'key: AGREEMENT_DB_URL$' < <(grep -A5 'name: DB_URL$' "$tmp/agreement.default.yaml") || fail "agreement DB_URL is not from AGREEMENT_DB_URL"
      grep -q 'key: RABBITMQ_URL$' < <(grep -A5 'name: RABBITMQ_URL$' "$tmp/agreement.default.yaml") || fail "agreement RABBITMQ_URL is not from the RABBITMQ_URL secret key"
      helm template r agreement --set env.agreementValidity=24h >"$tmp/agreement.validity.yaml" || fail "agreement env.agreementValidity does not render"
      [ "$(env_value "$tmp/agreement.validity.yaml" AGREEMENT_VALIDITY)" = 24h ] || fail "agreement env.agreementValidity not rendered as AGREEMENT_VALIDITY"
    fi
    if [ "$c" = rating ]; then
      # No ingress by default; the billing-invoicing pods are an opt-in peer and a peer opens only service.port.
      grep -q '^  ingress:' "$tmp/rating.all.yaml" && fail "rating networkPolicy admits ingress by default"
      helm template r rating --set networkPolicy.enabled=true --set networkPolicy.ingress.billingPods=true >"$tmp/rating.billing.yaml" || fail "rating networkPolicy.ingress.billingPods does not render"
      grep -q '^  ingress:' "$tmp/rating.billing.yaml" || fail "rating billingPods renders no ingress rule"
      grep -q 'app.kubernetes.io/name: billing-invoicing$' "$tmp/rating.billing.yaml" || fail "rating billingPods does not select the billing-invoicing pods"
      helm template r rating --set networkPolicy.enabled=true --set 'networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >"$tmp/rating.from.yaml" || fail "rating networkPolicy.ingress.from does not render"
      grep -q '^  ingress:' "$tmp/rating.from.yaml" || fail "rating networkPolicy.ingress.from renders no ingress rule"
      # Egress: the broker (5672/5671) and the issuer's JWKS (443) next to DNS and Postgres.
      for p in 443 5432 5672 5671; do grep -q "port: $p\$" "$tmp/rating.all.yaml" || fail "rating networkPolicy egress lacks port $p"; done
      # No setting is rendered until named; the service has no outbox and calls no service.
      for v in AUTH_ISSUER_URL AUTH_AUDIENCE CUSTOMER_ID_CLAIM_KEY APP_ENV; do
        grep -q "name: $v\$" "$tmp/rating.default.yaml" && fail "rating default renders $v"
      done
      grep -q 'OUTBOX_RETENTION' "$tmp/rating.default.yaml" && fail "rating default renders an outbox retention (the service has no outbox)"
      grep -q 'name: RATING_URL$' "$tmp/rating.default.yaml" && fail "rating default renders RATING_URL"
      grep -q 'key: RATING_DB_URL$' < <(grep -A5 'name: DB_URL$' "$tmp/rating.default.yaml") || fail "rating DB_URL is not from RATING_DB_URL"
      grep -q 'key: RABBITMQ_URL$' < <(grep -A5 'name: RABBITMQ_URL$' "$tmp/rating.default.yaml") || fail "rating RABBITMQ_URL is not from the RABBITMQ_URL secret key"
      helm template r rating --set env.authIssuerUrl=https://t.example/ --set env.authAudience=aud --set env.customerIdClaimKey=https://c.example/cid --set env.appEnv=production >"$tmp/rating.auth.yaml" || fail "rating settings do not render"
      [ "$(env_value "$tmp/rating.auth.yaml" AUTH_ISSUER_URL)" = https://t.example/ ] || fail "rating env.authIssuerUrl not rendered as AUTH_ISSUER_URL"
      [ "$(env_value "$tmp/rating.auth.yaml" AUTH_AUDIENCE)" = aud ] || fail "rating env.authAudience not rendered as AUTH_AUDIENCE"
      [ "$(env_value "$tmp/rating.auth.yaml" CUSTOMER_ID_CLAIM_KEY)" = https://c.example/cid ] || fail "rating env.customerIdClaimKey not rendered"
      [ "$(env_value "$tmp/rating.auth.yaml" APP_ENV)" = production ] || fail "rating env.appEnv not rendered as APP_ENV"
    fi
    if [ "$c" = rating ]; then
      # Usage rating asks Pricing as itself: PRICING_URL with a client-credentials token. Nothing is rendered until the url is named.
      for v in PRICING_URL AUTH_TOKEN_URL PRICING_CLIENT_ID PRICING_CLIENT_SECRET; do
        grep -q "name: $v\$" "$tmp/rating.default.yaml" && fail "rating default renders $v"
      done
      grep -q 'app.kubernetes.io/name: pricing$' "$tmp/rating.all.yaml" && fail "rating networkPolicy egress selects the pricing pods without env.pricing.url"
      RT_P="--set env.authAudience=aud --set env.pricing.url=http://r-pricing:8080 --set env.pricing.tokenUrl=https://t.example/oauth/token --set env.pricing.clientId=rating"
      # shellcheck disable=SC2086
      {
        helm template r rating $RT_P --set networkPolicy.enabled=true >"$tmp/rating.pricing.yaml" || fail "rating env.pricing does not render"
        [ "$(env_value "$tmp/rating.pricing.yaml" PRICING_URL)" = http://r-pricing:8080 ] || fail "rating env.pricing.url not rendered as PRICING_URL"
        [ "$(env_value "$tmp/rating.pricing.yaml" AUTH_TOKEN_URL)" = https://t.example/oauth/token ] || fail "rating env.pricing.tokenUrl not rendered as AUTH_TOKEN_URL"
        [ "$(env_value "$tmp/rating.pricing.yaml" PRICING_CLIENT_ID)" = rating ] || fail "rating env.pricing.clientId not rendered as PRICING_CLIENT_ID"
        grep -q 'secretKeyRef:' < <(grep -A3 'name: PRICING_CLIENT_SECRET$' "$tmp/rating.pricing.yaml") || fail "rating PRICING_CLIENT_SECRET is not a secretKeyRef"
        grep -q 'key: PRICING_CLIENT_SECRET$' < <(grep -A5 'name: PRICING_CLIENT_SECRET$' "$tmp/rating.pricing.yaml") || fail "rating PRICING_CLIENT_SECRET is not from the PRICING_CLIENT_SECRET key"
        # Egress reaches the pricing pods of the release on 8080.
        grep -q 'app.kubernetes.io/name: pricing$' "$tmp/rating.pricing.yaml" || fail "rating networkPolicy egress does not select the pricing pods"
        grep -q 'port: 8080$' "$tmp/rating.pricing.yaml" || fail "rating networkPolicy egress lacks the pricing port 8080"
        # The url needs the credential and the audience: the service does not start without them.
        helm template r rating --set env.authAudience=aud --set env.pricing.url=http://r-pricing:8080 --set env.pricing.clientId=rating >/dev/null 2>&1 && fail "rating renders env.pricing.url without env.pricing.tokenUrl"
        helm template r rating --set env.authAudience=aud --set env.pricing.url=http://r-pricing:8080 --set env.pricing.tokenUrl=https://t.example/oauth/token >/dev/null 2>&1 && fail "rating renders env.pricing.url without env.pricing.clientId"
        helm template r rating --set env.pricing.url=http://r-pricing:8080 --set env.pricing.tokenUrl=https://t.example/oauth/token --set env.pricing.clientId=rating >/dev/null 2>&1 && fail "rating renders env.pricing.url without env.authAudience"
      }
    fi
    if [ "$c" = pricing ]; then
      # The usage price endpoint's Service is off by default and needs the issuer and audience; Rating is the opt-in ingress peer.
      grep -q '^kind: Service$' "$tmp/pricing.default.yaml" && fail "pricing renders a Service by default"
      helm template r pricing --set service.enabled=true >/dev/null 2>&1 && fail "pricing renders its Service without env.authIssuerUrl and env.authAudience"
      helm template r pricing --set service.enabled=true --set env.authIssuerUrl=https://t.example/ >/dev/null 2>&1 && fail "pricing renders its Service without env.authAudience"
      helm template r pricing --set service.enabled=true --set env.authIssuerUrl=https://t.example/ --set env.authAudience=aud >"$tmp/pricing.service.yaml" || fail "pricing Service does not render"
      grep -q '^kind: Service$' "$tmp/pricing.service.yaml" || fail "pricing service.enabled renders no Service"
      grep -q '^  ingress:' "$tmp/pricing.all.yaml" && fail "pricing networkPolicy admits ingress by default"
      helm template r pricing --set networkPolicy.enabled=true --set networkPolicy.ingress.ratingPods=true >"$tmp/pricing.rating.yaml" || fail "pricing networkPolicy.ingress.ratingPods does not render"
      grep -q 'app.kubernetes.io/name: rating$' "$tmp/pricing.rating.yaml" || fail "pricing ratingPods does not select the rating pods"
    fi
    if [ "$c" = product-inventory ]; then
      # No ingress by default; the bff and order-management pods are opt-in peers and a peer opens only service.port.
      grep -q '^  ingress:' "$tmp/product-inventory.all.yaml" && fail "product-inventory networkPolicy admits ingress by default"
      helm template r product-inventory --set networkPolicy.enabled=true --set networkPolicy.ingress.bffPods=true >"$tmp/pi.bff.yaml" || fail "product-inventory networkPolicy.ingress.bffPods does not render"
      grep -q 'app.kubernetes.io/name: bff$' "$tmp/pi.bff.yaml" || fail "product-inventory bffPods does not select the bff pods"
      grep -q 'app.kubernetes.io/name: order-management$' "$tmp/pi.bff.yaml" && fail "product-inventory bffPods admits order-management"
      helm template r product-inventory --set networkPolicy.enabled=true --set networkPolicy.ingress.orderManagementPods=true >"$tmp/pi.om.yaml" || fail "product-inventory networkPolicy.ingress.orderManagementPods does not render"
      grep -q 'app.kubernetes.io/name: order-management$' "$tmp/pi.om.yaml" || fail "product-inventory orderManagementPods does not select the order-management pods"
      grep -q 'app.kubernetes.io/name: bff$' "$tmp/pi.om.yaml" && fail "product-inventory orderManagementPods admits the bff"
      helm template r product-inventory --set networkPolicy.enabled=true --set networkPolicy.ingress.recommendationPods=true >"$tmp/pi.rec.yaml" || fail "product-inventory networkPolicy.ingress.recommendationPods does not render"
      grep -q 'app.kubernetes.io/name: recommendation$' "$tmp/pi.rec.yaml" || fail "product-inventory recommendationPods does not select the recommendation pods"
      grep -q 'app.kubernetes.io/instance: r$' "$tmp/pi.rec.yaml" || fail "product-inventory recommendationPods selector is not scoped to the release (app.kubernetes.io/instance)"
      grep -q 'app.kubernetes.io/name: bff$' "$tmp/pi.rec.yaml" && fail "product-inventory recommendationPods admits the bff"
      grep -q 'app.kubernetes.io/name: order-management$' "$tmp/pi.rec.yaml" && fail "product-inventory recommendationPods admits order-management"
      grep -q 'app.kubernetes.io/name: recommendation$' "$tmp/pi.bff.yaml" && fail "product-inventory admits recommendation without recommendationPods"
      helm template r product-inventory --set networkPolicy.enabled=true --set 'networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >"$tmp/pi.from.yaml" || fail "product-inventory networkPolicy.ingress.from does not render"
      grep -q '^  ingress:' "$tmp/pi.from.yaml" || fail "product-inventory networkPolicy.ingress.from renders no ingress rule"
      # Egress: the broker and the issuer's JWKS (443) next to DNS and Postgres; it calls no service.
      for p in 443 5432 5672 5671; do grep -q "port: $p\$" "$tmp/product-inventory.all.yaml" || fail "product-inventory networkPolicy egress lacks port $p"; done
      # No Ingress object; ClusterIP only.
      grep -q 'kind: Ingress' "$tmp/product-inventory.all.yaml" && fail "product-inventory renders an Ingress"
      grep -q 'type: ClusterIP' "$tmp/product-inventory.default.yaml" || fail "product-inventory Service is not ClusterIP"
      for v in AUTH_ISSUER_URL AUTH_AUDIENCE CUSTOMER_ID_CLAIM_KEY APP_ENV ORDER_MANAGEMENT_URL; do
        grep -q "name: $v\$" "$tmp/product-inventory.default.yaml" && fail "product-inventory default renders $v"
      done
      grep -q 'OUTBOX_RETENTION' "$tmp/product-inventory.default.yaml" && fail "product-inventory default renders an outbox retention (the service has no outbox)"
      grep -q 'key: PRODUCT_INVENTORY_DB_URL$' < <(grep -A5 'name: DB_URL$' "$tmp/product-inventory.default.yaml") || fail "product-inventory DB_URL is not from PRODUCT_INVENTORY_DB_URL"
      grep -q 'key: RABBITMQ_URL$' < <(grep -A5 'name: RABBITMQ_URL$' "$tmp/product-inventory.default.yaml") || fail "product-inventory RABBITMQ_URL is not from the RABBITMQ_URL secret key"
      grep -q 'key: ERASURE_REF_KEY$' < <(grep -A5 'name: ERASURE_REF_KEY$' "$tmp/product-inventory.default.yaml") || fail "product-inventory ERASURE_REF_KEY is not a secretKeyRef to ERASURE_REF_KEY"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: ERASURE_REF_KEY$' "$tmp/product-inventory.default.yaml") || fail "product-inventory ERASURE_REF_KEY is not a secretKeyRef"
      helm template r product-inventory --set env.authIssuerUrl=https://t.example/ --set env.authAudience=aud --set env.customerIdClaimKey=https://c.example/cid --set env.appEnv=production >"$tmp/pi.auth.yaml" || fail "product-inventory settings do not render"
      [ "$(env_value "$tmp/pi.auth.yaml" AUTH_ISSUER_URL)" = https://t.example/ ] || fail "product-inventory env.authIssuerUrl not rendered as AUTH_ISSUER_URL"
      [ "$(env_value "$tmp/pi.auth.yaml" AUTH_AUDIENCE)" = aud ] || fail "product-inventory env.authAudience not rendered as AUTH_AUDIENCE"
      [ "$(env_value "$tmp/pi.auth.yaml" CUSTOMER_ID_CLAIM_KEY)" = https://c.example/cid ] || fail "product-inventory env.customerIdClaimKey not rendered"
      [ "$(env_value "$tmp/pi.auth.yaml" APP_ENV)" = production ] || fail "product-inventory env.appEnv not rendered as APP_ENV"
    fi
    if [ "$c" = resource-allocation ]; then
      # No ingress by default (no in-cluster HTTP caller); `from` peers open only service.port.
      grep -q '^  ingress:' "$tmp/resource-allocation.all.yaml" && fail "resource-allocation networkPolicy admits ingress by default"
      helm template r resource-allocation --set networkPolicy.enabled=true --set 'networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >"$tmp/ra.from.yaml" || fail "resource-allocation networkPolicy.ingress.from does not render"
      grep -q '^  ingress:' "$tmp/ra.from.yaml" || fail "resource-allocation networkPolicy.ingress.from renders no ingress rule"
      # Egress: the broker and the issuer's JWKS (443) next to DNS and Postgres; it calls no service.
      for p in 443 5432 5672 5671; do grep -q "port: $p\$" "$tmp/resource-allocation.all.yaml" || fail "resource-allocation networkPolicy egress lacks port $p"; done
      grep -q 'kind: Ingress' "$tmp/resource-allocation.all.yaml" && fail "resource-allocation renders an Ingress"
      grep -q 'type: ClusterIP' "$tmp/resource-allocation.default.yaml" || fail "resource-allocation Service is not ClusterIP"
      for v in AUTH_ISSUER_URL AUTH_AUDIENCE APP_ENV ERASURE_REF_KEY CUSTOMER_ID_CLAIM_KEY RESOURCE_INVENTORY_PROVIDER RESOURCE_INVENTORY_TIMEOUT RESOURCE_INVENTORY_ALLOW_STANDIN RESOURCE_STANDIN_SEED_POOLS; do
        grep -q "name: $v\$" "$tmp/resource-allocation.default.yaml" && fail "resource-allocation default renders $v"
      done
      [ "$(env_value "$tmp/resource-allocation.default.yaml" RESOURCE_ALLOCATION_OUTBOX_RETENTION)" = 168h ] || fail "resource-allocation default does not render RESOURCE_ALLOCATION_OUTBOX_RETENTION=168h"
      grep -q 'key: RESOURCE_ALLOCATION_DB_URL$' < <(grep -A5 'name: DB_URL$' "$tmp/resource-allocation.default.yaml") || fail "resource-allocation DB_URL is not from RESOURCE_ALLOCATION_DB_URL"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: DB_URL$' "$tmp/resource-allocation.default.yaml") || fail "resource-allocation DB_URL is not a secretKeyRef"
      grep -q 'key: RABBITMQ_URL$' < <(grep -A5 'name: RABBITMQ_URL$' "$tmp/resource-allocation.default.yaml") || fail "resource-allocation RABBITMQ_URL is not from the RABBITMQ_URL secret key"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: RABBITMQ_URL$' "$tmp/resource-allocation.default.yaml") || fail "resource-allocation RABBITMQ_URL is not a secretKeyRef"
      helm template r resource-allocation --set env.authIssuerUrl=https://t.example/ --set env.authAudience=aud --set env.appEnv=production --set env.outboxRetention=24h --set env.inventory.provider=standin --set env.inventory.timeout=5s --set-string env.inventory.allowStandin=true --set-string env.inventory.seedPools=false >"$tmp/ra.env.yaml" || fail "resource-allocation settings do not render"
      [ "$(env_value "$tmp/ra.env.yaml" AUTH_ISSUER_URL)" = https://t.example/ ] || fail "resource-allocation env.authIssuerUrl not rendered as AUTH_ISSUER_URL"
      [ "$(env_value "$tmp/ra.env.yaml" AUTH_AUDIENCE)" = aud ] || fail "resource-allocation env.authAudience not rendered as AUTH_AUDIENCE"
      [ "$(env_value "$tmp/ra.env.yaml" APP_ENV)" = production ] || fail "resource-allocation env.appEnv not rendered as APP_ENV"
      [ "$(env_value "$tmp/ra.env.yaml" RESOURCE_ALLOCATION_OUTBOX_RETENTION)" = 24h ] || fail "resource-allocation env.outboxRetention override not rendered"
      [ "$(env_value "$tmp/ra.env.yaml" RESOURCE_INVENTORY_PROVIDER)" = standin ] || fail "resource-allocation env.inventory.provider not rendered"
      [ "$(env_value "$tmp/ra.env.yaml" RESOURCE_INVENTORY_TIMEOUT)" = 5s ] || fail "resource-allocation env.inventory.timeout not rendered"
      [ "$(env_value "$tmp/ra.env.yaml" RESOURCE_INVENTORY_ALLOW_STANDIN)" = true ] || fail "resource-allocation env.inventory.allowStandin not rendered"
      [ "$(env_value "$tmp/ra.env.yaml" RESOURCE_STANDIN_SEED_POOLS)" = false ] || fail "resource-allocation env.inventory.seedPools=false not rendered"
    fi
    if [ "$c" = order-decomposition ]; then
      # It serves only the probes: no Service, no Ingress, no AUTH_* or secret besides DB_URL and RABBITMQ_URL, no ingress peer by default.
      grep -q '^kind: Service$' "$tmp/order-decomposition.default.yaml" && fail "order-decomposition renders a Service"
      grep -q 'kind: Ingress' "$tmp/order-decomposition.all.yaml" && fail "order-decomposition renders an Ingress"
      grep -q '^  ingress:' "$tmp/order-decomposition.all.yaml" && fail "order-decomposition networkPolicy admits ingress by default"
      helm template r order-decomposition --set networkPolicy.enabled=true --set 'networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >"$tmp/od.from.yaml" || fail "order-decomposition networkPolicy.ingress.from does not render"
      grep -q '^  ingress:' "$tmp/od.from.yaml" || fail "order-decomposition networkPolicy.ingress.from renders no ingress rule"
      for v in AUTH_ISSUER_URL AUTH_AUDIENCE APP_ENV ERASURE_REF_KEY SERVICE_CATALOG_URL ORDER_DECOMPOSITION_CATALOG_RESYNC_INTERVAL DECOMPOSITION_FIBER_OFFERING_IDS; do
        grep -q "name: $v\$" "$tmp/order-decomposition.default.yaml" && fail "order-decomposition default renders $v"
      done
      [ "$(env_value "$tmp/order-decomposition.default.yaml" ORDER_DECOMPOSITION_OUTBOX_RETENTION)" = 168h ] || fail "order-decomposition default does not render ORDER_DECOMPOSITION_OUTBOX_RETENTION=168h"
      [ "$(env_value "$tmp/order-decomposition.default.yaml" HTTP_PORT)" = 8080 ] || fail "order-decomposition default does not render HTTP_PORT=8080"
      grep -q 'key: ORDER_DECOMPOSITION_DB_URL$' < <(grep -A5 'name: DB_URL$' "$tmp/order-decomposition.default.yaml") || fail "order-decomposition DB_URL is not from ORDER_DECOMPOSITION_DB_URL"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: DB_URL$' "$tmp/order-decomposition.default.yaml") || fail "order-decomposition DB_URL is not a secretKeyRef"
      grep -q 'key: RABBITMQ_URL$' < <(grep -A5 'name: RABBITMQ_URL$' "$tmp/order-decomposition.default.yaml") || fail "order-decomposition RABBITMQ_URL is not from the RABBITMQ_URL secret key"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: RABBITMQ_URL$' "$tmp/order-decomposition.default.yaml") || fail "order-decomposition RABBITMQ_URL is not a secretKeyRef"
      grep -q 'path: /healthz$' "$tmp/order-decomposition.default.yaml" || fail "order-decomposition has no /healthz probe"
      grep -q 'path: /readyz$' "$tmp/order-decomposition.default.yaml" || fail "order-decomposition has no /readyz probe"
      # Egress: DNS, Postgres and the broker only; no 443 (no issuer) and no catalog rule until it is opted in.
      for p in 5432 5672 5671; do grep -q "port: $p\$" "$tmp/order-decomposition.all.yaml" || fail "order-decomposition networkPolicy egress lacks port $p"; done
      grep -q 'port: 443$' "$tmp/order-decomposition.all.yaml" && fail "order-decomposition networkPolicy has egress to 443"
      grep -q 'app.kubernetes.io/name: service-catalog$' "$tmp/order-decomposition.all.yaml" && fail "order-decomposition networkPolicy has egress to service-catalog by default"
      helm template r order-decomposition --set env.serviceCatalogUrl=http://r-service-catalog:8080 --set env.catalogResyncInterval=5m --set env.outboxRetention=24h >"$tmp/od.env.yaml" || fail "order-decomposition settings do not render"
      [ "$(env_value "$tmp/od.env.yaml" SERVICE_CATALOG_URL)" = http://r-service-catalog:8080 ] || fail "order-decomposition env.serviceCatalogUrl not rendered as SERVICE_CATALOG_URL"
      [ "$(env_value "$tmp/od.env.yaml" ORDER_DECOMPOSITION_CATALOG_RESYNC_INTERVAL)" = 5m ] || fail "order-decomposition env.catalogResyncInterval not rendered"
      [ "$(env_value "$tmp/od.env.yaml" ORDER_DECOMPOSITION_OUTBOX_RETENTION)" = 24h ] || fail "order-decomposition env.outboxRetention override not rendered"
      helm template r order-decomposition --set env.serviceCatalogUrl=http://x:8080 --set 'env.extra[0].name=SERVICE_CATALOG_URL' --set 'env.extra[0].value=http://y' >/dev/null 2>&1 && fail "order-decomposition renders env.extra SERVICE_CATALOG_URL next to env.serviceCatalogUrl"
      helm template r order-decomposition --set 'env.extra[0].name=SERVICE_CATALOG_URL' --set 'env.extra[0].value=http://y' >/dev/null 2>&1 || fail "order-decomposition refuses env.extra SERVICE_CATALOG_URL without env.serviceCatalogUrl"
      helm template r order-decomposition --set networkPolicy.enabled=true --set env.serviceCatalogUrl=http://x:8080 >"$tmp/od.np0.yaml" || fail "order-decomposition networkPolicy with a catalog url does not render"
      grep -q 'app.kubernetes.io/name: service-catalog$' "$tmp/od.np0.yaml" && fail "order-decomposition renders catalog egress without egress.serviceCatalog.enabled"
      helm template r order-decomposition --set networkPolicy.enabled=true --set networkPolicy.egress.serviceCatalog.enabled=true >"$tmp/od.np.yaml" || fail "order-decomposition networkPolicy.egress.serviceCatalog does not render"
      grep -q 'app.kubernetes.io/name: service-catalog$' "$tmp/od.np.yaml" || fail "order-decomposition catalog egress does not select the service-catalog pods"
      grep -q 'app.kubernetes.io/instance: r$' "$tmp/od.np.yaml" || fail "order-decomposition catalog egress is not scoped to the release (app.kubernetes.io/instance)"
      grep -q 'port: 8080$' < <(grep -A12 'app.kubernetes.io/name: service-catalog$' "$tmp/od.np.yaml") || fail "order-decomposition catalog egress lacks port 8080"
    fi
    if [ "$c" = service-catalog ]; then
      # No ingress by default; orderDecompositionPods admits only the release's order-decomposition pods on service.port; `from` still works.
      grep -q '^  ingress:' "$tmp/service-catalog.all.yaml" && fail "service-catalog networkPolicy admits ingress by default"
      helm template r service-catalog --set networkPolicy.enabled=true --set networkPolicy.ingress.orderDecompositionPods=true >"$tmp/sc.od.yaml" || fail "service-catalog networkPolicy.ingress.orderDecompositionPods does not render"
      grep -q '^  ingress:' "$tmp/sc.od.yaml" || fail "service-catalog orderDecompositionPods renders no ingress rule"
      grep -q 'app.kubernetes.io/name: order-decomposition$' "$tmp/sc.od.yaml" || fail "service-catalog orderDecompositionPods does not select the order-decomposition pods"
      grep -q 'app.kubernetes.io/instance: r$' "$tmp/sc.od.yaml" || fail "service-catalog orderDecompositionPods selector is not scoped to the release (app.kubernetes.io/instance)"
      helm template r service-catalog --set networkPolicy.enabled=true --set 'networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >"$tmp/sc.from.yaml" || fail "service-catalog networkPolicy.ingress.from does not render"
      grep -q '^  ingress:' "$tmp/sc.from.yaml" || fail "service-catalog networkPolicy.ingress.from renders no ingress rule"
      grep -q 'app.kubernetes.io/name: order-decomposition$' "$tmp/sc.from.yaml" && fail "service-catalog admits order-decomposition without orderDecompositionPods"
    fi
    if [ "$c" = recommendation ]; then
      # Stateless: no database, no Postgres egress, no ERASURE_REF_KEY; the API is a ClusterIP Service, never an Ingress; no ingress peer by default.
      grep -q 'type: ClusterIP' "$tmp/recommendation.default.yaml" || fail "recommendation Service is not ClusterIP"
      grep -q 'kind: Ingress' "$tmp/recommendation.all.yaml" && fail "recommendation renders an Ingress"
      grep -q '^  ingress:' "$tmp/recommendation.all.yaml" && fail "recommendation networkPolicy admits ingress by default"
      helm template r recommendation --set networkPolicy.enabled=true --set 'networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >"$tmp/rec.from.yaml" || fail "recommendation networkPolicy.ingress.from does not render"
      grep -q '^  ingress:' "$tmp/rec.from.yaml" || fail "recommendation networkPolicy.ingress.from renders no ingress rule"
      for v in DB_URL DB_MAX_OPEN_CONNS ERASURE_REF_KEY APP_ENV AUTH_ISSUER_URL CUSTOMER_ID_CLAIM_KEY PRODUCT_INVENTORY_URL AUTH_TOKEN_URL AUTH_AUDIENCE PRODUCT_INVENTORY_CLIENT_ID; do
        grep -q "name: $v\$" "$tmp/recommendation.default.yaml" && fail "recommendation default renders $v"
      done
      [ "$(env_value "$tmp/recommendation.default.yaml" HTTP_PORT)" = 8080 ] || fail "recommendation default does not render HTTP_PORT=8080"
      [ "$(env_value "$tmp/recommendation.default.yaml" CATALOG_CACHE_TTL)" = 30s ] || fail "recommendation default does not render CATALOG_CACHE_TTL=30s"
      grep -q 'key: RABBITMQ_URL$' < <(grep -A5 'name: RABBITMQ_URL$' "$tmp/recommendation.default.yaml") || fail "recommendation RABBITMQ_URL is not from the RABBITMQ_URL key"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: RABBITMQ_URL$' "$tmp/recommendation.default.yaml") || fail "recommendation RABBITMQ_URL is not a secretKeyRef"
      grep -q 'key: RECOMMENDATION_CLIENT_SECRET$' < <(grep -A5 'name: PRODUCT_INVENTORY_CLIENT_SECRET$' "$tmp/recommendation.default.yaml") || fail "recommendation PRODUCT_INVENTORY_CLIENT_SECRET is not from RECOMMENDATION_CLIENT_SECRET"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: PRODUCT_INVENTORY_CLIENT_SECRET$' "$tmp/recommendation.default.yaml") || fail "recommendation PRODUCT_INVENTORY_CLIENT_SECRET is not a secretKeyRef"
      grep -q 'path: /healthz$' "$tmp/recommendation.default.yaml" || fail "recommendation has no /healthz probe"
      grep -q 'path: /readyz$' "$tmp/recommendation.default.yaml" || fail "recommendation has no /readyz probe"
      # Egress: DNS, the broker and the issuer's token endpoint (443); no database, no JWKS.
      for p in 5672 5671 443; do grep -q "port: $p\$" "$tmp/recommendation.all.yaml" || fail "recommendation networkPolicy egress lacks port $p"; done
      grep -q 'port: 5432$' "$tmp/recommendation.all.yaml" && fail "recommendation networkPolicy has egress to Postgres"
      helm template r recommendation --set env.authTokenUrl=https://t.example/oauth/token --set env.authAudience=aud --set env.productInventory.url=http://r-product-inventory:8080 --set env.productInventory.clientId=rec --set env.productInventory.clientSecret.secretName=other --set env.productInventory.clientSecret.secretKey=K --set env.catalogCacheTtl=0 >"$tmp/rec.env.yaml" || fail "recommendation settings do not render"
      [ "$(env_value "$tmp/rec.env.yaml" AUTH_TOKEN_URL)" = https://t.example/oauth/token ] || fail "recommendation env.authTokenUrl not rendered as AUTH_TOKEN_URL"
      [ "$(env_value "$tmp/rec.env.yaml" AUTH_AUDIENCE)" = aud ] || fail "recommendation env.authAudience not rendered as AUTH_AUDIENCE"
      [ "$(env_value "$tmp/rec.env.yaml" PRODUCT_INVENTORY_URL)" = http://r-product-inventory:8080 ] || fail "recommendation env.productInventory.url not rendered"
      [ "$(env_value "$tmp/rec.env.yaml" PRODUCT_INVENTORY_CLIENT_ID)" = rec ] || fail "recommendation env.productInventory.clientId not rendered"
      grep -q 'name: other$' < <(grep -A5 'name: PRODUCT_INVENTORY_CLIENT_SECRET$' "$tmp/rec.env.yaml") || fail "recommendation clientSecret.secretName not used"
      grep -q 'key: K$' < <(grep -A5 'name: PRODUCT_INVENTORY_CLIENT_SECRET$' "$tmp/rec.env.yaml") || fail "recommendation clientSecret.secretKey not used"
      helm template r recommendation --set env.productInventory.clientSecret.secretKey= >"$tmp/rec.nosecret.yaml" || fail "recommendation renders no secretless setting"
      grep -q 'name: PRODUCT_INVENTORY_CLIENT_SECRET$' "$tmp/rec.nosecret.yaml" && fail "recommendation renders a client secret with an empty clientSecret.secretKey"
      # env.extra may not repeat a variable the chart renders (a duplicate env name), but may set one it does not.
      helm template r recommendation --set env.productInventory.url=http://x:8080 --set 'env.extra[0].name=PRODUCT_INVENTORY_URL' --set 'env.extra[0].value=http://y' >/dev/null 2>&1 && fail "recommendation renders a duplicate PRODUCT_INVENTORY_URL"
      helm template r recommendation --set 'env.extra[0].name=PRODUCT_INVENTORY_URL' --set 'env.extra[0].value=http://y' >/dev/null 2>&1 || fail "recommendation refuses PRODUCT_INVENTORY_URL in env.extra while env.productInventory.url is empty"
      helm template r recommendation --set 'env.extra[0].name=RABBITMQ_PASSIVE_DECLARE' --set-string 'env.extra[0].value=true' >/dev/null 2>&1 || fail "recommendation refuses an unrelated env.extra entry"
      # Product Inventory egress: only with the url, the pods of the release by default, port 8080.
      helm template r recommendation --set networkPolicy.enabled=true >"$tmp/rec.np0.yaml" || fail "recommendation networkPolicy does not render"
      grep -q 'app.kubernetes.io/name: product-inventory$' "$tmp/rec.np0.yaml" && fail "recommendation networkPolicy has egress to product-inventory without a url"
      helm template r recommendation --set networkPolicy.enabled=true --set env.productInventory.url=http://r-product-inventory:8080 >"$tmp/rec.np.yaml" || fail "recommendation networkPolicy with the url does not render"
      grep -q 'app.kubernetes.io/name: product-inventory$' "$tmp/rec.np.yaml" || fail "recommendation networkPolicy lacks egress to the product-inventory pods"
      grep -q 'app.kubernetes.io/instance: r$' "$tmp/rec.np.yaml" || fail "recommendation product-inventory egress is not scoped to the release (app.kubernetes.io/instance)"
      grep -q 'port: 8080$' < <(grep -A12 'app.kubernetes.io/name: product-inventory$' "$tmp/rec.np.yaml") || fail "recommendation product-inventory egress lacks port 8080"
    fi
    if [ "$c" = service-activation ]; then
      # No ingress by default (no in-cluster HTTP caller); `from` peers open only service.port.
      grep -q '^  ingress:' "$tmp/service-activation.all.yaml" && fail "service-activation networkPolicy admits ingress by default"
      helm template r service-activation --set networkPolicy.enabled=true --set 'networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >"$tmp/sa.from.yaml" || fail "service-activation networkPolicy.ingress.from does not render"
      grep -q '^  ingress:' "$tmp/sa.from.yaml" || fail "service-activation networkPolicy.ingress.from renders no ingress rule"
      # Egress: the broker and the issuer's JWKS (443) next to DNS and Postgres; it calls no service.
      for p in 443 5432 5672 5671; do grep -q "port: $p\$" "$tmp/service-activation.all.yaml" || fail "service-activation networkPolicy egress lacks port $p"; done
      grep -q 'kind: Ingress' "$tmp/service-activation.all.yaml" && fail "service-activation renders an Ingress"
      grep -q 'type: ClusterIP' "$tmp/service-activation.default.yaml" || fail "service-activation Service is not ClusterIP"
      for v in AUTH_ISSUER_URL AUTH_AUDIENCE APP_ENV ERASURE_REF_KEY CUSTOMER_ID_CLAIM_KEY SERVICE_ACTIVATION_MOCK_FAIL_APPLY SERVICE_ACTIVATION_MOCK_FAIL_TEST SERVICE_ACTIVATION_MOCK_FAIL_ROLLBACK; do
        grep -q "name: $v\$" "$tmp/service-activation.default.yaml" && fail "service-activation default renders $v"
      done
      [ "$(env_value "$tmp/service-activation.default.yaml" SERVICE_ACTIVATION_OUTBOX_RETENTION)" = 168h ] || fail "service-activation default does not render SERVICE_ACTIVATION_OUTBOX_RETENTION=168h"
      grep -q 'key: SERVICE_ACTIVATION_DB_URL$' < <(grep -A5 'name: DB_URL$' "$tmp/service-activation.default.yaml") || fail "service-activation DB_URL is not from SERVICE_ACTIVATION_DB_URL"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: DB_URL$' "$tmp/service-activation.default.yaml") || fail "service-activation DB_URL is not a secretKeyRef"
      grep -q 'key: RABBITMQ_URL$' < <(grep -A5 'name: RABBITMQ_URL$' "$tmp/service-activation.default.yaml") || fail "service-activation RABBITMQ_URL is not from the RABBITMQ_URL secret key"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: RABBITMQ_URL$' "$tmp/service-activation.default.yaml") || fail "service-activation RABBITMQ_URL is not a secretKeyRef"
      helm template r service-activation --set env.authIssuerUrl=https://t.example/ --set env.authAudience=aud --set env.appEnv=production --set env.outboxRetention=24h --set env.mockNms.failApply=bad --set env.mockNms.failTest=worse --set env.mockNms.failRollback=mock-nms:x >"$tmp/sa.env.yaml" || fail "service-activation settings do not render"
      [ "$(env_value "$tmp/sa.env.yaml" AUTH_ISSUER_URL)" = https://t.example/ ] || fail "service-activation env.authIssuerUrl not rendered as AUTH_ISSUER_URL"
      [ "$(env_value "$tmp/sa.env.yaml" AUTH_AUDIENCE)" = aud ] || fail "service-activation env.authAudience not rendered as AUTH_AUDIENCE"
      [ "$(env_value "$tmp/sa.env.yaml" APP_ENV)" = production ] || fail "service-activation env.appEnv not rendered as APP_ENV"
      [ "$(env_value "$tmp/sa.env.yaml" SERVICE_ACTIVATION_OUTBOX_RETENTION)" = 24h ] || fail "service-activation env.outboxRetention override not rendered"
      [ "$(env_value "$tmp/sa.env.yaml" SERVICE_ACTIVATION_MOCK_FAIL_APPLY)" = bad ] || fail "service-activation env.mockNms.failApply not rendered"
      [ "$(env_value "$tmp/sa.env.yaml" SERVICE_ACTIVATION_MOCK_FAIL_TEST)" = worse ] || fail "service-activation env.mockNms.failTest not rendered"
      [ "$(env_value "$tmp/sa.env.yaml" SERVICE_ACTIVATION_MOCK_FAIL_ROLLBACK)" = mock-nms:x ] || fail "service-activation env.mockNms.failRollback not rendered"
    fi
    if [ "$c" = resource-inventory ]; then
      # No ingress by default (no in-cluster HTTP caller); `from` peers open only service.port.
      grep -q '^  ingress:' "$tmp/resource-inventory.all.yaml" && fail "resource-inventory networkPolicy admits ingress by default"
      helm template r resource-inventory --set networkPolicy.enabled=true --set 'networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >"$tmp/ri.from.yaml" || fail "resource-inventory networkPolicy.ingress.from does not render"
      grep -q '^  ingress:' "$tmp/ri.from.yaml" || fail "resource-inventory networkPolicy.ingress.from renders no ingress rule"
      # Egress: the broker and the issuer's JWKS (443) next to DNS and Postgres; it calls no service.
      for p in 443 5432 5672 5671; do grep -q "port: $p\$" "$tmp/resource-inventory.all.yaml" || fail "resource-inventory networkPolicy egress lacks port $p"; done
      grep -q 'kind: Ingress' "$tmp/resource-inventory.all.yaml" && fail "resource-inventory renders an Ingress"
      grep -q 'type: ClusterIP' "$tmp/resource-inventory.default.yaml" || fail "resource-inventory Service is not ClusterIP"
      for v in AUTH_ISSUER_URL AUTH_AUDIENCE APP_ENV ERASURE_REF_KEY CUSTOMER_ID_CLAIM_KEY; do
        grep -q "name: $v\$" "$tmp/resource-inventory.default.yaml" && fail "resource-inventory default renders $v"
      done
      grep -q 'OUTBOX_RETENTION' "$tmp/resource-inventory.default.yaml" && fail "resource-inventory default renders an outbox retention (the service has no outbox)"
      grep -q 'key: RESOURCE_INVENTORY_DB_URL$' < <(grep -A5 'name: DB_URL$' "$tmp/resource-inventory.default.yaml") || fail "resource-inventory DB_URL is not from RESOURCE_INVENTORY_DB_URL"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: DB_URL$' "$tmp/resource-inventory.default.yaml") || fail "resource-inventory DB_URL is not a secretKeyRef"
      grep -q 'key: RABBITMQ_URL$' < <(grep -A5 'name: RABBITMQ_URL$' "$tmp/resource-inventory.default.yaml") || fail "resource-inventory RABBITMQ_URL is not from the RABBITMQ_URL secret key"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: RABBITMQ_URL$' "$tmp/resource-inventory.default.yaml") || fail "resource-inventory RABBITMQ_URL is not a secretKeyRef"
      helm template r resource-inventory --set env.authIssuerUrl=https://t.example/ --set env.authAudience=aud --set env.appEnv=production >"$tmp/ri.env.yaml" || fail "resource-inventory settings do not render"
      [ "$(env_value "$tmp/ri.env.yaml" AUTH_ISSUER_URL)" = https://t.example/ ] || fail "resource-inventory env.authIssuerUrl not rendered as AUTH_ISSUER_URL"
      [ "$(env_value "$tmp/ri.env.yaml" AUTH_AUDIENCE)" = aud ] || fail "resource-inventory env.authAudience not rendered as AUTH_AUDIENCE"
      [ "$(env_value "$tmp/ri.env.yaml" APP_ENV)" = production ] || fail "resource-inventory env.appEnv not rendered as APP_ENV"
    fi
    if [ "$c" = service-inventory ]; then
      # No ingress by default (no in-cluster HTTP caller); `from` peers open only service.port.
      grep -q '^  ingress:' "$tmp/service-inventory.all.yaml" && fail "service-inventory networkPolicy admits ingress by default"
      helm template r service-inventory --set networkPolicy.enabled=true --set 'networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >"$tmp/si.from.yaml" || fail "service-inventory networkPolicy.ingress.from does not render"
      grep -q '^  ingress:' "$tmp/si.from.yaml" || fail "service-inventory networkPolicy.ingress.from renders no ingress rule"
      # Egress: the broker and the issuer's JWKS (443) next to DNS and Postgres; it calls no service.
      for p in 443 5432 5672 5671; do grep -q "port: $p\$" "$tmp/service-inventory.all.yaml" || fail "service-inventory networkPolicy egress lacks port $p"; done
      grep -q 'kind: Ingress' "$tmp/service-inventory.all.yaml" && fail "service-inventory renders an Ingress"
      grep -q 'type: ClusterIP' "$tmp/service-inventory.default.yaml" || fail "service-inventory Service is not ClusterIP"
      for v in AUTH_ISSUER_URL AUTH_AUDIENCE APP_ENV ERASURE_REF_KEY CUSTOMER_ID_CLAIM_KEY; do
        grep -q "name: $v\$" "$tmp/service-inventory.default.yaml" && fail "service-inventory default renders $v"
      done
      grep -q 'OUTBOX_RETENTION' "$tmp/service-inventory.default.yaml" && fail "service-inventory default renders an outbox retention (the service has no outbox)"
      grep -q 'key: SERVICE_INVENTORY_DB_URL$' < <(grep -A5 'name: DB_URL$' "$tmp/service-inventory.default.yaml") || fail "service-inventory DB_URL is not from SERVICE_INVENTORY_DB_URL"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: DB_URL$' "$tmp/service-inventory.default.yaml") || fail "service-inventory DB_URL is not a secretKeyRef"
      grep -q 'key: RABBITMQ_URL$' < <(grep -A5 'name: RABBITMQ_URL$' "$tmp/service-inventory.default.yaml") || fail "service-inventory RABBITMQ_URL is not from the RABBITMQ_URL secret key"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: RABBITMQ_URL$' "$tmp/service-inventory.default.yaml") || fail "service-inventory RABBITMQ_URL is not a secretKeyRef"
      helm template r service-inventory --set env.authIssuerUrl=https://t.example/ --set env.authAudience=aud --set env.customerIdClaimKey=https://c.example/cid --set env.appEnv=production >"$tmp/si.env.yaml" || fail "service-inventory settings do not render"
      [ "$(env_value "$tmp/si.env.yaml" AUTH_ISSUER_URL)" = https://t.example/ ] || fail "service-inventory env.authIssuerUrl not rendered as AUTH_ISSUER_URL"
      [ "$(env_value "$tmp/si.env.yaml" AUTH_AUDIENCE)" = aud ] || fail "service-inventory env.authAudience not rendered as AUTH_AUDIENCE"
      [ "$(env_value "$tmp/si.env.yaml" CUSTOMER_ID_CLAIM_KEY)" = https://c.example/cid ] || fail "service-inventory env.customerIdClaimKey not rendered"
      [ "$(env_value "$tmp/si.env.yaml" APP_ENV)" = production ] || fail "service-inventory env.appEnv not rendered as APP_ENV"
    fi
    if [ "$c" = service-ordering ]; then
      # No ingress by default (no in-cluster HTTP caller); `from` peers open only service.port.
      grep -q '^  ingress:' "$tmp/service-ordering.all.yaml" && fail "service-ordering networkPolicy admits ingress by default"
      helm template r service-ordering --set networkPolicy.enabled=true --set 'networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >"$tmp/so.from.yaml" || fail "service-ordering networkPolicy.ingress.from does not render"
      grep -q '^  ingress:' "$tmp/so.from.yaml" || fail "service-ordering networkPolicy.ingress.from renders no ingress rule"
      # Egress: the broker and the issuer's JWKS (443) next to DNS and Postgres; it calls no service.
      for p in 443 5432 5672 5671; do grep -q "port: $p\$" "$tmp/service-ordering.all.yaml" || fail "service-ordering networkPolicy egress lacks port $p"; done
      grep -q 'kind: Ingress' "$tmp/service-ordering.all.yaml" && fail "service-ordering renders an Ingress"
      grep -q 'type: ClusterIP' "$tmp/service-ordering.default.yaml" || fail "service-ordering Service is not ClusterIP"
      for v in AUTH_ISSUER_URL AUTH_AUDIENCE APP_ENV ERASURE_REF_KEY CUSTOMER_ID_CLAIM_KEY SERVICE_ORDERING_FULFILMENT_TIMEOUT SERVICE_ORDERING_FULFILMENT_INTERVAL SERVICE_ORDERING_RESOURCE_ALLOCATION; do
        grep -q "name: $v\$" "$tmp/service-ordering.default.yaml" && fail "service-ordering default renders $v"
      done
      [ "$(env_value "$tmp/service-ordering.default.yaml" SERVICE_ORDERING_OUTBOX_RETENTION)" = 168h ] || fail "service-ordering default does not render SERVICE_ORDERING_OUTBOX_RETENTION=168h"
      grep -q 'key: SERVICE_ORDERING_DB_URL$' < <(grep -A5 'name: DB_URL$' "$tmp/service-ordering.default.yaml") || fail "service-ordering DB_URL is not from SERVICE_ORDERING_DB_URL"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: DB_URL$' "$tmp/service-ordering.default.yaml") || fail "service-ordering DB_URL is not a secretKeyRef"
      grep -q 'key: RABBITMQ_URL$' < <(grep -A5 'name: RABBITMQ_URL$' "$tmp/service-ordering.default.yaml") || fail "service-ordering RABBITMQ_URL is not from the RABBITMQ_URL secret key"
      grep -q 'secretKeyRef:' < <(grep -A3 'name: RABBITMQ_URL$' "$tmp/service-ordering.default.yaml") || fail "service-ordering RABBITMQ_URL is not a secretKeyRef"
      helm template r service-ordering --set env.authIssuerUrl=https://t.example/ --set env.authAudience=aud --set env.appEnv=production --set env.fulfilmentTimeout=10m --set env.fulfilmentInterval=5s --set env.resourceAllocation=false --set env.outboxRetention=24h >"$tmp/so.env.yaml" || fail "service-ordering settings do not render"
      [ "$(env_value "$tmp/so.env.yaml" AUTH_ISSUER_URL)" = https://t.example/ ] || fail "service-ordering env.authIssuerUrl not rendered as AUTH_ISSUER_URL"
      [ "$(env_value "$tmp/so.env.yaml" AUTH_AUDIENCE)" = aud ] || fail "service-ordering env.authAudience not rendered as AUTH_AUDIENCE"
      [ "$(env_value "$tmp/so.env.yaml" APP_ENV)" = production ] || fail "service-ordering env.appEnv not rendered as APP_ENV"
      [ "$(env_value "$tmp/so.env.yaml" SERVICE_ORDERING_FULFILMENT_TIMEOUT)" = 10m ] || fail "service-ordering env.fulfilmentTimeout not rendered"
      [ "$(env_value "$tmp/so.env.yaml" SERVICE_ORDERING_FULFILMENT_INTERVAL)" = 5s ] || fail "service-ordering env.fulfilmentInterval not rendered"
      [ "$(env_value "$tmp/so.env.yaml" SERVICE_ORDERING_RESOURCE_ALLOCATION)" = false ] || fail "service-ordering env.resourceAllocation=false not rendered"
      [ "$(env_value "$tmp/so.env.yaml" SERVICE_ORDERING_OUTBOX_RETENTION)" = 24h ] || fail "service-ordering env.outboxRetention not rendered"
    fi
    if [ "$c" = order-management ]; then
      # No ingress by default; the bff pods are an opt-in peer and a peer opens only service.port.
      grep -q '^  ingress:' "$tmp/order-management.all.yaml" && fail "order-management networkPolicy admits ingress by default"
      helm template r order-management --set networkPolicy.enabled=true --set networkPolicy.ingress.bffPods=true >"$tmp/om.bff.yaml" || fail "order-management networkPolicy.ingress.bffPods does not render"
      grep -q '^  ingress:' "$tmp/om.bff.yaml" || fail "order-management bffPods renders no ingress rule"
      grep -q 'app.kubernetes.io/name: bff$' "$tmp/om.bff.yaml" || fail "order-management bffPods does not select the bff pods"
      helm template r order-management --set networkPolicy.enabled=true --set 'networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >"$tmp/om.from.yaml" || fail "order-management networkPolicy.ingress.from does not render"
      grep -q '^  ingress:' "$tmp/om.from.yaml" || fail "order-management networkPolicy.ingress.from renders no ingress rule"
      # Egress: the broker (5672/5671), Product Inventory (8080) and the issuer (443) next to DNS and Postgres.
      for p in 8080 443 5432 5672 5671; do grep -q "port: $p\$" "$tmp/order-management.all.yaml" || fail "order-management networkPolicy egress lacks port $p"; done
      # No optional setting is rendered until named (DB_URL, RABBITMQ_URL, ERASURE_REF_KEY and the outbox retention always are).
      for v in AUTH_ISSUER_URL AUTH_AUDIENCE CUSTOMER_ID_CLAIM_KEY APP_ENV PRODUCT_INVENTORY_URL AUTH_TOKEN_URL PRODUCT_INVENTORY_CLIENT_ID PRODUCT_INVENTORY_CLIENT_SECRET; do
        grep -q "name: $v\$" "$tmp/order-management.default.yaml" && fail "order-management default renders $v"
      done
      grep -q 'key: ORDER_MANAGEMENT_DB_URL$' < <(grep -A5 'name: DB_URL$' "$tmp/order-management.default.yaml") || fail "order-management DB_URL is not from ORDER_MANAGEMENT_DB_URL"
      grep -q 'key: RABBITMQ_URL$' < <(grep -A5 'name: RABBITMQ_URL$' "$tmp/order-management.default.yaml") || fail "order-management RABBITMQ_URL is not from the RABBITMQ_URL secret key"
      grep -q 'key: ERASURE_REF_KEY$' < <(grep -A5 'name: ERASURE_REF_KEY$' "$tmp/order-management.default.yaml") || fail "order-management ERASURE_REF_KEY is not a secretKeyRef"
      [ "$(env_value "$tmp/order-management.default.yaml" ORDER_MANAGEMENT_OUTBOX_RETENTION)" = 168h ] || fail "order-management env.outboxRetention not rendered as ORDER_MANAGEMENT_OUTBOX_RETENTION (168h)"
      helm template r order-management --set env.outboxRetention=24h >"$tmp/om.ret.yaml" || fail "order-management env.outboxRetention does not render"
      [ "$(env_value "$tmp/om.ret.yaml" ORDER_MANAGEMENT_OUTBOX_RETENTION)" = 24h ] || fail "order-management env.outboxRetention override not rendered"
      helm template r order-management --set env.authIssuerUrl=https://t.example/ --set env.authAudience=aud --set env.customerIdClaimKey=https://c.example/cid --set env.appEnv=production --set env.productInventory.url=http://pi:8080 --set env.productInventory.tokenUrl=https://t.example/oauth/token --set env.productInventory.clientId=om --set env.productInventory.clientSecret.secretKey=OM_PI_SECRET >"$tmp/order-management.auth.yaml" || fail "order-management settings do not render"
      [ "$(env_value "$tmp/order-management.auth.yaml" AUTH_ISSUER_URL)" = https://t.example/ ] || fail "order-management env.authIssuerUrl not rendered as AUTH_ISSUER_URL"
      [ "$(env_value "$tmp/order-management.auth.yaml" AUTH_AUDIENCE)" = aud ] || fail "order-management env.authAudience not rendered as AUTH_AUDIENCE"
      [ "$(env_value "$tmp/order-management.auth.yaml" CUSTOMER_ID_CLAIM_KEY)" = https://c.example/cid ] || fail "order-management env.customerIdClaimKey not rendered"
      [ "$(env_value "$tmp/order-management.auth.yaml" APP_ENV)" = production ] || fail "order-management env.appEnv not rendered as APP_ENV"
      [ "$(env_value "$tmp/order-management.auth.yaml" PRODUCT_INVENTORY_URL)" = http://pi:8080 ] || fail "order-management env.productInventory.url not rendered as PRODUCT_INVENTORY_URL"
      [ "$(env_value "$tmp/order-management.auth.yaml" AUTH_TOKEN_URL)" = https://t.example/oauth/token ] || fail "order-management env.productInventory.tokenUrl not rendered as AUTH_TOKEN_URL"
      [ "$(env_value "$tmp/order-management.auth.yaml" PRODUCT_INVENTORY_CLIENT_ID)" = om ] || fail "order-management env.productInventory.clientId not rendered"
      grep -q 'key: OM_PI_SECRET$' < <(grep -A5 'name: PRODUCT_INVENTORY_CLIENT_SECRET$' "$tmp/order-management.auth.yaml") || fail "order-management PRODUCT_INVENTORY_CLIENT_SECRET is not a secretKeyRef"
    fi
    if [ "$c" = geo-address ]; then
      # No ingress peer by default (qualification reaches it over RabbitMQ only); a peer opens only service.port.
      grep -q '^  ingress:' "$tmp/geo-address.all.yaml" && fail "geo-address networkPolicy admits ingress by default"
      helm template r geo-address --set networkPolicy.enabled=true --set 'networkPolicy.ingress.from[0].podSelector.matchLabels.app=ops' >"$tmp/geo.from.yaml" || fail "geo-address networkPolicy.ingress.from does not render"
      grep -q '^  ingress:' "$tmp/geo.from.yaml" || fail "geo-address networkPolicy.ingress.from renders no ingress rule"
      # The service has no auth; the id key is a secretKeyRef, absent until named (the umbrella requires it).
      grep -q 'name: AUTH_' "$tmp/geo-address.default.yaml" && fail "geo-address default renders AUTH_* env"
      grep -q 'name: GEO_ADDRESS_ID_KEY$' "$tmp/geo-address.default.yaml" && fail "geo-address default renders GEO_ADDRESS_ID_KEY"
      grep -q 'key: GEO_ADDRESS_DB_URL$' < <(grep -A5 'name: DB_URL$' "$tmp/geo-address.default.yaml") || fail "geo-address DB_URL is not from GEO_ADDRESS_DB_URL"
      helm template r geo-address --set env.idKey.secretKey=GEO_ADDRESS_ID_KEY >"$tmp/geo.key.yaml" || fail "geo-address env.idKey does not render"
      grep -q 'key: GEO_ADDRESS_ID_KEY$' < <(grep -A5 'name: GEO_ADDRESS_ID_KEY$' "$tmp/geo.key.yaml") || fail "geo-address GEO_ADDRESS_ID_KEY is not a secretKeyRef"
      [ "$(env_value "$tmp/geo.key.yaml" GEO_GAZETTEER_STRICT)" = true ] || fail "geo-address does not default to GEO_GAZETTEER_STRICT=true"
      [ -z "$(env_value "$tmp/geo.key.yaml" GEO_UNSERVED_CITIES)" ] || fail "geo-address env.unservedCities does not default to empty"
      helm template r geo-address --set env.idKey.secretKey=GEO_ADDRESS_ID_KEY --set env.unservedCities=Atlantis --set env.gazetteerStrict=false >"$tmp/geo.opt.yaml" || fail "geo-address env.unservedCities/gazetteerStrict do not render"
      [ "$(env_value "$tmp/geo.opt.yaml" GEO_UNSERVED_CITIES)" = Atlantis ] || fail "geo-address env.unservedCities not rendered as GEO_UNSERVED_CITIES"
      [ "$(env_value "$tmp/geo.opt.yaml" GEO_GAZETTEER_STRICT)" = false ] || fail "geo-address env.gazetteerStrict=false not rendered as GEO_GAZETTEER_STRICT"
    fi
    if [ "$c" = bff ]; then
      # Default is the shared durable queue (safe without declare rights): one replica only.
      [ "$(env_value "$tmp/bff.default.yaml" EVENTS_QUEUE_MODE)" = shared ] || fail "bff default is not EVENTS_QUEUE_MODE=shared"
      helm template r bff --set autoscaling.enabled=true >/dev/null 2>&1 && fail "bff default (shared) renders with autoscaling.enabled"
      helm template r bff --set replicaCount=2 >/dev/null 2>&1 && fail "bff default (shared) renders with replicaCount 2"
      helm template r bff --set env.eventsQueueMode=shared >/dev/null 2>&1 || fail "bff shared mode does not render with one replica"
      helm template r bff --set env.eventsQueueMode=shared --set autoscaling.enabled=true >/dev/null 2>&1 && fail "bff shared mode renders with autoscaling.enabled"
      helm template r bff --set env.eventsQueueMode=shared --set replicaCount=2 >/dev/null 2>&1 && fail "bff shared mode renders with replicaCount 2"
      # Opt-in exclusive mode: every replica gets every event, so it scales (replicas and HPA).
      helm template r bff --set env.eventsQueueMode=exclusive --set replicaCount=2 >"$tmp/bff.two.yaml" || fail "bff exclusive does not render with replicaCount 2"
      grep -q '^  replicas: 2$' "$tmp/bff.two.yaml" || fail "bff exclusive replicaCount 2 not rendered"
      [ "$(env_value "$tmp/bff.two.yaml" EVENTS_QUEUE_MODE)" = exclusive ] || fail "bff exclusive mode not rendered as EVENTS_QUEUE_MODE=exclusive"
      helm template r bff --set env.eventsQueueMode=exclusive --set autoscaling.enabled=true >"$tmp/bff.hpa.yaml" || fail "bff exclusive does not render with autoscaling.enabled"
      grep -q '^kind: HorizontalPodAutoscaler' "$tmp/bff.hpa.yaml" || fail "bff exclusive autoscaling.enabled renders no HPA"
      # The scale-down stabilization window must be rendered into the HPA's spec.behavior.scaleDown (not
      # scaleUp, not dropped), equal to the chart default, and an override must reach it too.
      key=spec.behavior.scaleDown.stabilizationWindowSeconds
      want=$(yaml_path bff/values.yaml - "autoscaling.${key#spec.}")
      [ -n "$want" ] || fail "bff values.yaml has no autoscaling.${key#spec.} default"
      got=$(yaml_path "$tmp/bff.hpa.yaml" HorizontalPodAutoscaler "$key")
      [ "$got" = "$want" ] || fail "bff HPA renders $key '$got', chart default is '$want'"
      helm template r bff --set env.eventsQueueMode=exclusive --set autoscaling.enabled=true \
        --set "autoscaling.${key#spec.}=123" >"$tmp/bff.win.yaml" || fail "bff HPA does not render with a window override"
      [ "$(yaml_path "$tmp/bff.win.yaml" HorizontalPodAutoscaler "$key")" = 123 ] || fail "bff HPA ignores the $key override"
      # Shared mode (the default) renders no HPA; shared + autoscaling.enabled is rejected above.
      [ "$(count HorizontalPodAutoscaler "$tmp/bff.default.yaml")" = 0 ] || fail "bff default (shared) renders an HPA"
      helm template r bff --set env.eventsQueueMode=bogus >/dev/null 2>&1 && fail "bff renders with an unknown eventsQueueMode"
      # The payment capture settings are forwarded when set and absent (so the BFF defaults to the mock) when not.
      for v in APP_ENV PAYMENT_CAPTURE_PROVIDER PAYMENT_CAPTURE_PUBLISHABLE_KEY PAYMENT_CAPTURE_ALLOW_MOCK; do
        grep -q "name: $v\$" "$tmp/bff.default.yaml" && fail "bff default renders $v"
      done
      helm template r bff --set env.appEnv=production --set env.paymentCaptureProvider=acme \
        --set env.paymentCapturePublishableKey=pk_live_x --set env.paymentCaptureAllowMock=true >"$tmp/bff.pay.yaml" || fail "bff payment capture settings do not render"
      [ "$(env_value "$tmp/bff.pay.yaml" APP_ENV)" = production ] || fail "bff env.appEnv not rendered as APP_ENV"
      [ "$(env_value "$tmp/bff.pay.yaml" PAYMENT_CAPTURE_PROVIDER)" = acme ] || fail "bff env.paymentCaptureProvider not rendered"
      [ "$(env_value "$tmp/bff.pay.yaml" PAYMENT_CAPTURE_PUBLISHABLE_KEY)" = pk_live_x ] || fail "bff env.paymentCapturePublishableKey not rendered"
      [ "$(env_value "$tmp/bff.pay.yaml" PAYMENT_CAPTURE_ALLOW_MOCK)" = true ] || fail "bff env.paymentCaptureAllowMock not rendered"
    fi
    if [ "$c" = appointment ]; then
      # The BFF-only ingress rule, and the auth settings forwarded when set (not set when empty).
      grep -q 'app.kubernetes.io/name: bff' "$tmp/appointment.all.yaml" || fail "appointment networkPolicy does not admit the bff pods"
      grep -q 'name: AUTH_ISSUER_URL$' "$tmp/appointment.default.yaml" && fail "appointment default renders AUTH_ISSUER_URL"
      helm template r appointment --set env.authIssuerUrl=https://t.example/ --set env.authAudience=aud >"$tmp/appointment.auth.yaml" || fail "appointment auth settings do not render"
      [ "$(env_value "$tmp/appointment.auth.yaml" AUTH_ISSUER_URL)" = https://t.example/ ] || fail "appointment env.authIssuerUrl not rendered as AUTH_ISSUER_URL"
      [ "$(env_value "$tmp/appointment.auth.yaml" AUTH_AUDIENCE)" = aud ] || fail "appointment env.authAudience not rendered as AUTH_AUDIENCE"
    fi
    if [ "$c" = bff ]; then
      grep -q 'name: APPOINTMENT_' "$tmp/bff.default.yaml" && fail "bff default renders APPOINTMENT_*"
      helm template r bff --set env.appointment.url=http://a:8080 >/dev/null 2>&1 && fail "bff renders APPOINTMENT_URL without a clientId"
      helm template r bff --set env.appointment.url=http://a:8080 --set env.appointment.clientId=bff >"$tmp/bff.appt.yaml" || fail "bff appointment settings do not render"
      for v in APPOINTMENT_URL APPOINTMENT_CLIENT_ID APPOINTMENT_CLIENT_SECRET; do grep -q "name: $v\$" "$tmp/bff.appt.yaml" || fail "bff does not render $v"; done
      grep -q secretKeyRef < <(grep -A4 'name: APPOINTMENT_CLIENT_SECRET' "$tmp/bff.appt.yaml") || fail "bff APPOINTMENT_CLIENT_SECRET is not from a secret"
      # Order Management: off by default; a url needs a clientId; the secret comes from a Secret; the egress follows the url.
      grep -q 'name: ORDER_MANAGEMENT_' "$tmp/bff.default.yaml" && fail "bff default renders ORDER_MANAGEMENT_*"
      helm template r bff --set env.orderManagement.url=http://om:8080 >/dev/null 2>&1 && fail "bff renders ORDER_MANAGEMENT_URL without a clientId"
      helm template r bff --set env.orderManagement.url=http://om:8080 --set env.orderManagement.clientId=bff >"$tmp/bff.om.yaml" || fail "bff order management settings do not render"
      [ "$(env_value "$tmp/bff.om.yaml" ORDER_MANAGEMENT_URL)" = http://om:8080 ] || fail "bff env.orderManagement.url not rendered as ORDER_MANAGEMENT_URL"
      [ "$(env_value "$tmp/bff.om.yaml" ORDER_MANAGEMENT_CLIENT_ID)" = bff ] || fail "bff env.orderManagement.clientId not rendered as ORDER_MANAGEMENT_CLIENT_ID"
      grep -q secretKeyRef < <(grep -A4 'name: ORDER_MANAGEMENT_CLIENT_SECRET' "$tmp/bff.om.yaml") || fail "bff ORDER_MANAGEMENT_CLIENT_SECRET is not from a secret"
      # env.extra must not duplicate a name the chart renders from env.orderManagement / env.appointment.
      helm template r bff --set env.orderManagement.url=http://om:8080 --set env.orderManagement.clientId=bff --set 'env.extra[0].name=ORDER_MANAGEMENT_URL' --set 'env.extra[0].value=http://x' >/dev/null 2>&1 && fail "bff renders env.extra ORDER_MANAGEMENT_* next to env.orderManagement.url"
      helm template r bff --set env.appointment.url=http://a:8080 --set env.appointment.clientId=bff --set 'env.extra[0].name=APPOINTMENT_URL' --set 'env.extra[0].value=http://x' >/dev/null 2>&1 && fail "bff renders env.extra APPOINTMENT_* next to env.appointment.url"
      helm template r bff --set 'env.extra[0].name=ORDER_MANAGEMENT_URL' --set 'env.extra[0].value=http://x' >/dev/null 2>&1 || fail "bff refuses env.extra ORDER_MANAGEMENT_* without env.orderManagement.url"
      helm template r bff --set networkPolicy.enabled=true >"$tmp/bff.np.yaml" || fail "bff networkPolicy does not render"
      grep -q 'app.kubernetes.io/name: order-management$' "$tmp/bff.np.yaml" && fail "bff networkPolicy has egress to order-management without a url"
      helm template r bff --set networkPolicy.enabled=true --set env.orderManagement.url=http://om:8080 --set env.orderManagement.clientId=bff >"$tmp/bff.om.np.yaml" || fail "bff networkPolicy with order management does not render"
      grep -q 'app.kubernetes.io/name: order-management$' "$tmp/bff.om.np.yaml" || fail "bff networkPolicy lacks egress to the order-management pods"
      # Product Inventory: off by default; a url needs a clientId; the secret comes from a Secret; the egress follows the url.
      grep -q 'name: PRODUCT_INVENTORY_' "$tmp/bff.default.yaml" && fail "bff default renders PRODUCT_INVENTORY_*"
      helm template r bff --set env.productInventory.url=http://pi:8080 >/dev/null 2>&1 && fail "bff renders PRODUCT_INVENTORY_URL without a clientId"
      helm template r bff --set env.productInventory.url=http://pi:8080 --set env.productInventory.clientId=bff >"$tmp/bff.pi.yaml" || fail "bff product inventory settings do not render"
      [ "$(env_value "$tmp/bff.pi.yaml" PRODUCT_INVENTORY_URL)" = http://pi:8080 ] || fail "bff env.productInventory.url not rendered as PRODUCT_INVENTORY_URL"
      [ "$(env_value "$tmp/bff.pi.yaml" PRODUCT_INVENTORY_CLIENT_ID)" = bff ] || fail "bff env.productInventory.clientId not rendered as PRODUCT_INVENTORY_CLIENT_ID"
      grep -q 'key: PRODUCT_INVENTORY_CLIENT_SECRET$' < <(grep -A4 'name: PRODUCT_INVENTORY_CLIENT_SECRET' "$tmp/bff.pi.yaml") || fail "bff PRODUCT_INVENTORY_CLIENT_SECRET is not a secretKeyRef on its default key"
      helm template r bff --set env.productInventory.url=http://pi:8080 --set env.productInventory.clientId=bff --set env.productInventory.secretName=pi-sec --set env.productInventory.clientSecretKey=K >"$tmp/bff.pi2.yaml" || fail "bff product inventory secret overrides do not render"
      grep -q 'name: pi-sec$' < <(grep -A4 'name: PRODUCT_INVENTORY_CLIENT_SECRET' "$tmp/bff.pi2.yaml") || fail "bff env.productInventory.secretName not used"
      helm template r bff --set env.productInventory.url=http://pi:8080 --set env.productInventory.clientId=bff --set 'env.extra[0].name=PRODUCT_INVENTORY_URL' --set 'env.extra[0].value=http://x' >/dev/null 2>&1 && fail "bff renders env.extra PRODUCT_INVENTORY_* next to env.productInventory.url"
      helm template r bff --set 'env.extra[0].name=PRODUCT_INVENTORY_URL' --set 'env.extra[0].value=http://x' >/dev/null 2>&1 || fail "bff refuses env.extra PRODUCT_INVENTORY_* without env.productInventory.url"
      grep -q 'app.kubernetes.io/name: product-inventory$' "$tmp/bff.np.yaml" && fail "bff networkPolicy has egress to product-inventory without a url"
      helm template r bff --set networkPolicy.enabled=true --set env.productInventory.url=http://pi:8080 --set env.productInventory.clientId=bff >"$tmp/bff.pi.np.yaml" || fail "bff networkPolicy with product inventory does not render"
      grep -q 'app.kubernetes.io/name: product-inventory$' "$tmp/bff.pi.np.yaml" || fail "bff networkPolicy lacks egress to the product-inventory pods"
    fi
    missing=$(containers_missing_resources "$tmp/$c.default.yaml") || fail "$c: could not parse the rendered YAML (needs python3 with PyYAML)"
    [ -z "$missing" ] || fail "$c: $missing"
    mounted=$(token_mounted "$tmp/$c.default.yaml") || fail "$c: could not parse the rendered YAML (needs python3 with PyYAML)"
    [ -z "$mounted" ] || fail "$c: service account token mounted by default: $mounted"
  fi
  kc "$tmp/$c.all.yaml"
done
echo "helm charts OK"
