#!/usr/bin/env bash
# Offline test for republish-offerings.sh against a stub RabbitMQ management API (curl and sleep
# shims on PATH). Knobs: STUB_REPLY is the catalog's reply payload (default {"republished":2}),
# STUB_UNROUTED=1 answers the publish with routed=false, STUB_NOREPLY=1 never answers,
# STUB_QUEUE_FAIL=1 fails the queue PUT.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="$here/republish-offerings.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/bin"
fail() { echo "FAIL: $*" >&2; exit 1; }
# expect <rc> <stderr-fragment> <label>: the last run must have exited rc with the fragment on stderr.
expect() {
  [ "$rc" = "$1" ] || fail "$3: rc=$rc (want $1): $err"
  grep -q -- "$2" <<<"$err" || fail "$3: stderr lacks '$2': $err"
}

cat >"$work/bin/curl" <<'SHIM'
#!/usr/bin/env bash
method=GET url=""
while [ $# -gt 0 ]; do
  case "$1" in
    -X) method="$2"; shift 2 ;;
    -d) data="$2"; shift 2 ;;
    -u|-H) shift 2 ;;
    -*) shift ;;
    *) url="$1"; shift ;;
  esac
done
body=""
if [ "${data:-}" = "@-" ]; then body="$(cat)"; elif [ -n "${data:-}" ]; then body="$data"; fi
echo "$method $url" >>"$STUB_DIR/calls"
case "$method $url" in
  "PUT "*/queues/*) [ -z "${STUB_QUEUE_FAIL:-}" ] || exit 22 ;;
  "DELETE "*/queues/*) ;;
  "POST "*/publish)
    echo "$body" >"$STUB_DIR/published"
    [ -z "${STUB_UNROUTED:-}" ] || { echo '{"routed":false}'; exit 0; }
    echo '{"routed":true}' ;;
  "POST "*/get)
    [ -z "${STUB_NOREPLY:-}" ] || { echo '[]'; exit 0; }
    jq -nc --arg c "$(jq -r .properties.correlation_id "$STUB_DIR/published")" --arg p "${STUB_REPLY:-{\"republished\":2\}}" \
      '[{properties:{correlation_id:"other"},payload:"{}"},{properties:{correlation_id:$c},payload:$p}]' ;;
esac
SHIM
printf '#!/usr/bin/env bash\nexit 0\n' >"$work/bin/sleep"
chmod +x "$work/bin/curl" "$work/bin/sleep"

# run <args...>: runs the script with a fresh stub state; sets out, err and rc.
run() {
  export STUB_DIR="$work/state"; rm -rf "$STUB_DIR"; mkdir -p "$STUB_DIR"
  rc=0; PATH="$work/bin:$PATH" REPUBLISH_TIMEOUT=2 bash "$script" "$@" >"$work/out" 2>"$work/err" || rc=$?
  out="$(cat "$work/out")"; err="$(cat "$work/err")"
}

run
[ "$rc" = 0 ] || fail "default run: rc=$rc $err"
[ "$out" = '{"republished":2}' ] || fail "default run printed: $out"
[ "$(jq -r .routing_key "$STUB_DIR/published")" = cmd.catalog.offering.republish ] || fail "wrong routing key"
[ "$(jq -r .payload "$STUB_DIR/published")" = '{}' ] || fail "default payload must be {}"
grep -q "POST .*/exchanges/%2F/catalog_events/publish" "$STUB_DIR/calls" || fail "not published on catalog_events"
grep -q "DELETE .*/queues/" "$STUB_DIR/calls" || fail "reply queue not removed"

run --usage-prices-only
[ "$rc" = 0 ] || fail "usage-only run: rc=$rc $err"
[ "$(jq -r .payload "$STUB_DIR/published")" = '{"usagePricesOnly":true}' ] || fail "usage-only payload: $(cat "$STUB_DIR/published")"

STUB_REPLY='{"error":"internal error","code":"INTERNAL"}' run
[ "$rc" = 1 ] || fail "error reply must exit 1, got $rc"
grep -q "the catalog refused" <<<"$err" || fail "error reply message: $err"

STUB_UNROUTED=1 run
expect 1 "not routed" unrouted

STUB_NOREPLY=1 run
expect 1 "no reply within 2s" noreply

STUB_QUEUE_FAIL=1 run
expect 1 "not reachable" queue-failure

run --bogus
[ "$rc" = 2 ] || fail "unknown flag must exit 2, got $rc"

echo "republish-offerings.test.sh: ok"
