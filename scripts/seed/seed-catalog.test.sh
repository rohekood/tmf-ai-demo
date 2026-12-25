#!/usr/bin/env bash
# Offline test for seed-catalog.sh. Runs the script against a stub RabbitMQ management API:
# `curl` and `sleep` shims on PATH, state in a scratch dir. Covers the opt-out, unreachable
# API, the ensure/lookup/create logic (created, already exists, create failed, no reply,
# bad list reply), the retry sleep on unrouted publishes, the reply queue's x-expires and
# the TERM/INT traps.
#
# Stub knobs (env, read by the curl shim): STUB_LISTS_<n> is the list reply per entity
# (category, specification, offering; default []), STUB_CREATE_<n> the create reply
# (default {"id":"<n>-id"}), STUB_NOREPLY=1 never answers, STUB_UNROUTED=<n> answers the
# first n publishes with routed=false, STUB_QUEUE_FAIL=1 fails the queue PUT.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="$here/seed-catalog.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/bin"
fail() { echo "FAIL: $*" >&2; exit 1; }

cat >"$work/bin/curl" <<'SHIM'
#!/usr/bin/env bash
# curl shim: logs "METHOD URL" and bodies to $STUB_DIR, answers like the management API.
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
  "PUT "*/queues/*)
    echo "$body" >"$STUB_DIR/queue-args"
    [ -z "${STUB_QUEUE_FAIL:-}" ] || exit 22 ;;
  "DELETE "*/queues/*) ;;
  "POST "*/publish)
    n=$(($(cat "$STUB_DIR/publishes" 2>/dev/null || echo 0) + 1)); echo "$n" >"$STUB_DIR/publishes"
    echo "$body" >>"$STUB_DIR/published"
    if [ "$n" -le "${STUB_UNROUTED:-0}" ]; then echo '{"routed":false}'; exit 0; fi
    jq -r '.routing_key' <<<"$body" >"$STUB_DIR/key"; jq -r '.properties.correlation_id' <<<"$body" >"$STUB_DIR/corr"
    echo '{"routed":true}' ;;
  "POST "*/get)
    [ -z "${STUB_NOREPLY:-}" ] || { echo '[]'; exit 0; }
    key="$(cat "$STUB_DIR/key")"; entity="$(cut -d. -f3 <<<"$key")"; kind="$(cut -d. -f1 <<<"$key")"
    if [ "$kind" = query ]; then var="STUB_LISTS_$entity"; payload="${!var:-[]}"
    else var="STUB_CREATE_$entity"; id="$entity-id"
      [ "$(jq -r '.payload | fromjson | .name' <<<"$(tail -n1 "$STUB_DIR/published")")" != Fiber ] || id=fiber-id
      payload="${!var:-{\"id\":\"$id\"\}}"; fi
    jq -nc --arg c "$(cat "$STUB_DIR/corr")" --arg p "$payload" '[{properties:{correlation_id:$c},payload:$p}]' ;;
esac
SHIM
cat >"$work/bin/sleep" <<'SHIM'
#!/usr/bin/env bash
echo "$*" >>"$STUB_DIR/sleeps"
if [ -n "${STUB_SLOW_SLEEP:-}" ]; then touch "$STUB_DIR/sleeping"; exec /bin/sleep 0.2; fi
SHIM
chmod +x "$work/bin/curl" "$work/bin/sleep"

# run <name> [env...]: runs the script against a fresh stub state; sets $out, $rc, $STUB_DIR.
run() {
  export STUB_DIR="$work/$1"; shift
  rm -rf "$STUB_DIR"; mkdir -p "$STUB_DIR"
  rc=0
  out="$(env "$@" PATH="$work/bin:$PATH" STUB_DIR="$STUB_DIR" MGMT_URL=http://stub "$script" 2>&1)" || rc=$?
}
expect() { grep -q -- "$2" <<<"$out" || fail "$1: expected '$2' in: $out"; }

# --- opt-out and unreachable API (real curl, nothing listens on port 1) ---
out="$(SEED_CATALOG=false MGMT_URL=http://127.0.0.1:1 "$script")"
expect "opt-out" "skipping"
if err="$(SEED_TIMEOUT=2 MGMT_URL=http://127.0.0.1:1 "$script" 2>&1)"; then fail "expected failure with unreachable RabbitMQ"; fi
grep -q "management API not reachable" <<<"$err" || fail "wrong error: $err"

# --- everything missing: all three entities are created, offering carries the ids ---
run create
[ "$rc" = 0 ] || fail "create: rc=$rc: $out"
expect create 'created category "Internet" (category-id)'
expect create 'created category "Fiber" (fiber-id)'
expect create 'created specification "Fiber Internet 1000" (specification-id)'
expect create 'created offering "Fiber Internet 1000" (offering-id)'
expect create 'created specification "Fiber Internet 500 Installed" (specification-id)'
expect create 'created offering "Fiber Internet 500 Installed" (offering-id)'
expect create 'done: category=category-id fiber=fiber-id specification=specification-id offering=offering-id installed-offering=offering-id'
offering="$(jq -c 'select(.routing_key == "cmd.catalog.offering.create") | .payload | fromjson | select(.name == "Fiber Internet 1000")' "$STUB_DIR/published")"
[ "$(jq -c '.categoryIds' <<<"$offering")" = '["category-id","fiber-id"]' ] || fail "categoryIds: $offering"
[ "$(jq -r '.productSpecId' <<<"$offering")" = specification-id ] || fail "productSpecId: $offering"
grep -q '^DELETE .*seed.catalog' "$STUB_DIR/calls" || fail "reply queue not deleted on exit"

# --- the install-fee offering: monthly recurring price plus a one_time fee with a tax
# category (a key of Pricing's PRICING_TAX_RATES), in the same categories so it qualifies ---
installed="$(jq -c 'select(.routing_key == "cmd.catalog.offering.create") | .payload | fromjson | select(.name == "Fiber Internet 500 Installed")' "$STUB_DIR/published")"
[ -n "$installed" ] || fail "install-fee offering not created"
[ "$(jq -c '.categoryIds' <<<"$installed")" = '["category-id","fiber-id"]' ] || fail "installed categoryIds: $installed"
[ "$(jq -r '[.isSellable, .lifecycleStatus] | join(",")' <<<"$installed")" = 'true,Active' ] || fail "installed not Active+sellable: $installed"
[ "$(jq -c '[.productOfferingPrice[] | select(.priceType == "recurring") | [.unitOfMeasure, .price.value]]' <<<"$installed")" = '[["month",29.9]]' ] || fail "installed recurring price: $installed"
[ "$(jq -c '[.productOfferingPrice[] | select(.priceType == "one_time") | [.price.value, .price.unit, .tax]]' <<<"$installed")" = '[[99,"EUR",[{"taxCategory":"reduced"}]]]' ] || fail "installed one_time fee: $installed"
[ "$(jq -c '[.productOfferingPrice[].id] | unique | length' <<<"$installed")" = 2 ] || fail "installed price ids not distinct: $installed"

# --- reply queue expires on its own, so a SIGKILLed seed leaves nothing behind ---
jq -e '.arguments["x-expires"] | type == "number" and . > 0' "$STUB_DIR/queue-args" >/dev/null || fail "reply queue lacks x-expires: $(cat "$STUB_DIR/queue-args")"

# --- correlation ids: random per message, never repeated within a run or across runs (the
# catalog derives the entity id from it, so a reused one returns another entity's row) ---
corr_ids() { jq -r '.properties.correlation_id' "$work/$1/published"; }
first_ids="$(corr_ids create)"
[ "$(wc -l <<<"$first_ids")" -ge 4 ] || fail "corr: expected several publishes: $first_ids"
[ "$(sort -u <<<"$first_ids" | wc -l)" = "$(wc -l <<<"$first_ids")" ] || fail "corr: repeated within a run: $first_ids"
grep -qE '^seed-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$' <<<"$(head -n1 <<<"$first_ids")" || fail "corr: not a uuid: $first_ids"
run create_again
[ "$rc" = 0 ] || fail "create_again: rc=$rc: $out"
shared="$(comm -12 <(sort <<<"$first_ids") <(corr_ids create_again | sort))"
[ -z "$shared" ] || fail "corr: two runs reuse a correlation id: $shared"

# --- already exists: looked up by exact name, nothing created ---
run exists \
  STUB_LISTS_category='[{"id":"c1","name":"Other"},{"id":"c2","name":"Internet"},{"id":"c3","name":"Fiber"}]' \
  STUB_LISTS_specification='[{"id":"s1","name":"Fiber Internet 1000"},{"id":"s2","name":"Fiber Internet 500 Installed"}]' \
  STUB_LISTS_offering='[{"id":"o1","name":"Fiber Internet 1000"},{"id":"o2","name":"Fiber Internet 500 Installed"}]'
[ "$rc" = 0 ] || fail "exists: rc=$rc: $out"
expect exists 'category "Internet" already exists (c2)'
expect exists 'offering "Fiber Internet 500 Installed" already exists (o2)'
expect exists 'done: category=c2 fiber=c3 specification=s1 offering=o1 installed-offering=o2'
if grep -q 'cmd.catalog' "$STUB_DIR/published"; then fail "exists: created something"; fi

# --- partial state (the original offering seeded by an older run): only the new entities are created ---
run partial \
  STUB_LISTS_category='[{"id":"c2","name":"Internet"},{"id":"c3","name":"Fiber"}]' \
  STUB_LISTS_specification='[{"id":"s1","name":"Fiber Internet 1000"}]' \
  STUB_LISTS_offering='[{"id":"o1","name":"Fiber Internet 1000"}]'
[ "$rc" = 0 ] || fail "partial: rc=$rc: $out"
expect partial 'offering "Fiber Internet 1000" already exists (o1)'
expect partial 'created offering "Fiber Internet 500 Installed"'
[ "$(grep -c 'cmd.catalog' "$STUB_DIR/published")" = 2 ] || fail "partial: expected 2 creates (spec + offering): $(cat "$STUB_DIR/published")"

# --- create failed: reply without an id, then no reply at all ---
run createfail STUB_CREATE_category='{"error":"boom"}'
[ "$rc" != 0 ] || fail "createfail: expected failure"
expect createfail 'creating category "Internet" failed: {"error":"boom"}'
run noreply STUB_NOREPLY=1 STUB_SLOW_SLEEP= SEED_TIMEOUT=1
[ "$rc" != 0 ] || fail "noreply: expected failure"
expect noreply 'did not answer query.catalog.category.list'

# --- list reply that is not an array is an error ---
run badlist STUB_LISTS_category='{"error":"x"}'
[ "$rc" != 0 ] || fail "badlist: expected failure"
expect badlist 'unexpected reply'

# --- queue creation failing past the timeout ---
run queuefail STUB_QUEUE_FAIL=1 SEED_TIMEOUT=1
[ "$rc" != 0 ] || fail "queuefail: expected failure"
expect queuefail 'management API not reachable'

# --- unrouted publishes (catalog bindings not declared yet) sleep between retries ---
run unrouted STUB_UNROUTED=3
[ "$rc" = 0 ] || fail "unrouted: rc=$rc: $out"
[ "$(wc -l <"$STUB_DIR/sleeps")" -ge 3 ] || fail "unrouted: expected a sleep per failed publish, got: $(cat "$STUB_DIR/sleeps")"
[ "$(cat "$STUB_DIR/publishes")" -le 17 ] || fail "unrouted: busy-looped: $(cat "$STUB_DIR/publishes") publishes"

# --- TERM and INT clean up the reply queue and exit with the conventional status ---
set -m
for sig in TERM INT; do
  export STUB_DIR="$work/sig-$sig"; rm -rf "$STUB_DIR"; mkdir -p "$STUB_DIR"
  env STUB_UNROUTED=1000000 STUB_SLOW_SLEEP=1 PATH="$work/bin:$PATH" MGMT_URL=http://stub "$script" >/dev/null 2>&1 &
  pid=$!
  for _ in $(seq 100); do [ -e "$STUB_DIR/sleeping" ] && break; /bin/sleep 0.1; done
  [ -e "$STUB_DIR/sleeping" ] || { kill -KILL "$pid"; fail "$sig: seed never reached its retry sleep"; }
  # Signal the whole job (its own process group): bash runs a trap only once its foreground
  # child (the $(...) subshell) is done, and the signal ends that child too.
  kill -"$sig" -- "-$pid"
  rc=0; wait "$pid" || rc=$?
  want=143; [ "$sig" = INT ] && want=130
  [ "$rc" = "$want" ] || fail "$sig: exit $rc, want $want"
  grep -q '^DELETE .*seed.catalog' "$STUB_DIR/calls" || fail "$sig: reply queue not deleted"
done
set +m
echo "seed-catalog.test.sh: ok"
