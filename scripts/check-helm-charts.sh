#!/usr/bin/env bash
# Lints and renders every chart under releases/charts (and the tmf-platform umbrella) twice:
# with defaults, then with the autoscaling / podDisruptionBudget / networkPolicy flags on.
# Asserts the defaults render no HPA, PDB or NetworkPolicy (opt-in only), the flags render them,
# every container carries cpu/memory requests and a resources.limits.memory (parsed from the
# rendered YAML, so a memory request alone does not count), the bff defaults to the shared
# events-queue mode and refuses to scale there (HPA flag or replicaCount > 1) but scales in the
# opt-in exclusive mode, and (when kubeconform is on PATH)
# that every rendered manifest is schema-valid. Works on a temp copy so `helm dependency update`
# never leaves charts/ behind in the repository.
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cp -R "$repo/releases/charts" "$tmp/charts"
cd "$tmp/charts"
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
kc() { if command -v kubeconform >/dev/null; then kubeconform -strict -summary "$1" >/dev/null || fail "kubeconform rejected $1"; fi; }

mocks=" mock-billing mock-gis mock-inventory "
# Charts with no HPA: the mocks must stay one consumer.
noscale="$mocks"
for c in */; do
  c=${c%/}
  helm lint "$c" >/dev/null || fail "helm lint $c"
  helm template r "$c" >"$tmp/$c.default.yaml" || fail "helm template $c (defaults)"
  for k in NetworkPolicy HorizontalPodAutoscaler PodDisruptionBudget; do
    [ "$(count $k "$tmp/$c.default.yaml")" = 0 ] || fail "$c renders $k by default"
  done
  kc "$tmp/$c.default.yaml"

  if [ "$c" = tmf-platform ]; then
    : >"$tmp/flags.yaml"
    for s in */; do
      s=${s%/}; [ "$s" = tmf-platform ] && continue
      { echo "$s:"; echo "  enabled: true"; echo "  networkPolicy: {enabled: true}"
        case "$noscale" in *" $s "*) ;; *) echo "  autoscaling: {enabled: true}" ;; esac
        # The bff may only autoscale with every replica receiving every event.
        [ "$s" = bff ] && echo "  env: {eventsQueueMode: exclusive}"
        case "$mocks" in *" $s "*) ;; *) echo "  podDisruptionBudget: {enabled: true}" ;; esac
      } >>"$tmp/flags.yaml"
    done
    args=(-f "$tmp/flags.yaml")
  else
    printf 'networkPolicy: {enabled: true}\n' >"$tmp/flags.yaml"
    case "$noscale" in *" $c "*) ;; *) printf 'autoscaling: {enabled: true}\n' >>"$tmp/flags.yaml" ;; esac
    [ "$c" = bff ] && printf 'env: {eventsQueueMode: exclusive}\n' >>"$tmp/flags.yaml"
    case "$mocks" in *" $c "*) ;; *) printf 'podDisruptionBudget: {enabled: true}\n' >>"$tmp/flags.yaml" ;; esac
    args=(-f "$tmp/flags.yaml")
  fi
  helm template r "$c" "${args[@]}" >"$tmp/$c.all.yaml" || fail "helm template $c (flags on)"
  [ "$(count NetworkPolicy "$tmp/$c.all.yaml")" -ge 1 ] || fail "$c: networkPolicy.enabled renders no NetworkPolicy"
  if [ "$c" != tmf-platform ]; then
    case "$mocks" in
      *" $c "*) ;;
      *) [ "$(count PodDisruptionBudget "$tmp/$c.all.yaml")" = 1 ] || fail "$c: no PDB" ;;
    esac
    case "$noscale" in
      *" $c "*) [ "$(count HorizontalPodAutoscaler "$tmp/$c.all.yaml")" = 0 ] || fail "$c renders an HPA" ;;
      *) [ "$(count HorizontalPodAutoscaler "$tmp/$c.all.yaml")" = 1 ] || fail "$c: no HPA"
         grep -q '^  replicas:' "$tmp/$c.all.yaml" && fail "$c: Deployment keeps replicas while the HPA is on" ;;
    esac
    if [ "$c" = bff ]; then
      # Default is the shared durable queue (safe without declare rights): one replica only.
      grep -A1 'name: EVENTS_QUEUE_MODE' "$tmp/bff.default.yaml" | grep -q 'value: "shared"' || fail "bff default is not EVENTS_QUEUE_MODE=shared"
      helm template r bff --set autoscaling.enabled=true >/dev/null 2>&1 && fail "bff default (shared) renders with autoscaling.enabled"
      helm template r bff --set replicaCount=2 >/dev/null 2>&1 && fail "bff default (shared) renders with replicaCount 2"
      helm template r bff --set env.eventsQueueMode=shared >/dev/null 2>&1 || fail "bff shared mode does not render with one replica"
      helm template r bff --set env.eventsQueueMode=shared --set autoscaling.enabled=true >/dev/null 2>&1 && fail "bff shared mode renders with autoscaling.enabled"
      helm template r bff --set env.eventsQueueMode=shared --set replicaCount=2 >/dev/null 2>&1 && fail "bff shared mode renders with replicaCount 2"
      # Opt-in exclusive mode: every replica gets every event, so it scales (replicas and HPA).
      helm template r bff --set env.eventsQueueMode=exclusive --set replicaCount=2 >"$tmp/bff.two.yaml" || fail "bff exclusive does not render with replicaCount 2"
      grep -q '^  replicas: 2$' "$tmp/bff.two.yaml" || fail "bff exclusive replicaCount 2 not rendered"
      grep -A1 'name: EVENTS_QUEUE_MODE' "$tmp/bff.two.yaml" | grep -q 'value: "exclusive"' || fail "bff exclusive mode not rendered as EVENTS_QUEUE_MODE=exclusive"
      helm template r bff --set env.eventsQueueMode=exclusive --set autoscaling.enabled=true >"$tmp/bff.hpa.yaml" || fail "bff exclusive does not render with autoscaling.enabled"
      grep -q '^kind: HorizontalPodAutoscaler' "$tmp/bff.hpa.yaml" || fail "bff exclusive autoscaling.enabled renders no HPA"
      # The long scale-down stabilization window (300s) must actually be rendered in the HPA, not only the HPA itself.
      win=$(grep -A3 '^  behavior:' "$tmp/bff.hpa.yaml" | grep -A2 'scaleDown:' | grep -c 'stabilizationWindowSeconds: 300$' || true)
      [ "$win" = 1 ] || fail "bff HPA does not render scaleDown stabilizationWindowSeconds: 300"
      # Shared mode (the default) renders no HPA at all.
      [ "$(count HorizontalPodAutoscaler "$tmp/bff.default.yaml")" = 0 ] || fail "bff default (shared) renders an HPA"
      helm template r bff --set env.eventsQueueMode=shared >"$tmp/bff.shared.yaml" || fail "bff shared mode does not render"
      [ "$(count HorizontalPodAutoscaler "$tmp/bff.shared.yaml")" = 0 ] || fail "bff shared mode renders an HPA"
      helm template r bff --set env.eventsQueueMode=bogus >/dev/null 2>&1 && fail "bff renders with an unknown eventsQueueMode"
    fi
    missing=$(containers_missing_resources "$tmp/$c.default.yaml") || fail "$c: could not parse the rendered YAML (needs python3 with PyYAML)"
    [ -z "$missing" ] || fail "$c: $missing"
  fi
  kc "$tmp/$c.all.yaml"
done
echo "helm charts OK"
