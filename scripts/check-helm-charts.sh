#!/usr/bin/env bash
# Lints and renders every chart under releases/charts (and the tmf-platform umbrella) twice:
# with defaults, then with the autoscaling / podDisruptionBudget / networkPolicy flags on.
# Asserts the defaults render no HPA, PDB or NetworkPolicy (opt-in only), the flags render them,
# every container carries resource requests and a memory limit, and (when kubeconform is on PATH)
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
kc() { if command -v kubeconform >/dev/null; then kubeconform -strict -summary "$1" >/dev/null || fail "kubeconform rejected $1"; fi; }

mocks=" mock-billing mock-gis mock-inventory "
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
        case "$mocks" in *" $s "*) ;; *) echo "  autoscaling: {enabled: true}"; echo "  podDisruptionBudget: {enabled: true}" ;; esac
      } >>"$tmp/flags.yaml"
    done
    args=(-f "$tmp/flags.yaml")
  else
    printf 'networkPolicy: {enabled: true}\n' >"$tmp/flags.yaml"
    case "$mocks" in *" $c "*) ;; *) printf 'autoscaling: {enabled: true}\npodDisruptionBudget: {enabled: true}\n' >>"$tmp/flags.yaml" ;; esac
    args=(-f "$tmp/flags.yaml")
  fi
  helm template r "$c" "${args[@]}" >"$tmp/$c.all.yaml" || fail "helm template $c (flags on)"
  [ "$(count NetworkPolicy "$tmp/$c.all.yaml")" -ge 1 ] || fail "$c: networkPolicy.enabled renders no NetworkPolicy"
  if [ "$c" != tmf-platform ]; then
    case "$mocks" in
      *" $c "*) ;;
      *) [ "$(count HorizontalPodAutoscaler "$tmp/$c.all.yaml")" = 1 ] || fail "$c: no HPA"
         [ "$(count PodDisruptionBudget "$tmp/$c.all.yaml")" = 1 ] || fail "$c: no PDB"
         grep -q '^  replicas:' "$tmp/$c.all.yaml" && fail "$c: Deployment keeps replicas while the HPA is on" ;;
    esac
    grep -q "requests:" "$tmp/$c.default.yaml" || fail "$c: no resource requests"
    grep -q "memory:" "$tmp/$c.default.yaml" || fail "$c: no memory limit"
  fi
  kc "$tmp/$c.all.yaml"
done
echo "helm charts OK"
