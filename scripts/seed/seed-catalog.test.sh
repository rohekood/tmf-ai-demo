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
# first n publishes with routed=false, STUB_QUEUE_FAIL=1 fails the queue PUT. The service
# catalog (GET/PATCH /serviceSpecification/<id>, RFS_CPE and CFS_HSI): STUB_SC_SPEC and
# STUB_SC_CFS are the GET replies of RFS_CPE and CFS_HSI (default the migration's links; after a
# PATCH the GET answers with what was written), STUB_SC_DOWN=<n> fails the first n GETs,
# STUB_PATCH_FAIL=1 answers the PATCH of STUB_PATCH_FAIL_ON (default RFS_CPE) with an error (the
# one-spec-per-offering 409); bodies land in $STUB_DIR/patched-<id> ($STUB_DIR/patched: RFS_CPE).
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
  "GET "*/serviceSpecification/*)
    spec="${url##*/}"
    n=$(($(cat "$STUB_DIR/sc-gets" 2>/dev/null || echo 0) + 1)); echo "$n" >"$STUB_DIR/sc-gets"
    [ "$n" -gt "${STUB_SC_DOWN:-0}" ] || exit 7
    # A PATCHed specification answers with what was written (like the real catalog).
    if [ -e "$STUB_DIR/sc-state-$spec" ]; then jq -c --arg id "$spec" '{id: $id} + .' "$STUB_DIR/sc-state-$spec"; exit 0; fi
    case "$spec" in
      RFS_CPE) var=STUB_SC_SPEC; default='{"id":"RFS_CPE","productOffering":[{"id":"PO_WIFI6_ROUTER"}]}' ;;
      CFS_HSI) var=STUB_SC_CFS; default='{"id":"CFS_HSI","productOffering":[{"id":"PO_FIBER_1G_BUNDLE"},{"id":"PO_FIBER_SERVICE"}]}' ;;
    esac
    echo "${!var:-$default}" ;;
  "PATCH "*/serviceSpecification/*)
    spec="${url##*/}"
    echo "$body" >>"$STUB_DIR/patched-$spec"
    [ "$spec" != RFS_CPE ] || echo "$body" >>"$STUB_DIR/patched"
    [ -z "${STUB_PATCH_FAIL:-}" ] || [ "$spec" != "${STUB_PATCH_FAIL_ON:-RFS_CPE}" ] || exit 22
    echo "$body" >"$STUB_DIR/sc-state-$spec"
    echo '{}' ;;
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
      [ "$(jq -r '.payload | fromjson | .name' <<<"$(tail -n1 "$STUB_DIR/published")")" != Devices ] || id=devices-id
      [ "$(jq -r '.payload | fromjson | .name' <<<"$(tail -n1 "$STUB_DIR/published")")" != "Fiber Internet 500 Installed" ] || [ "$entity" != offering ] || id=installed-offering-id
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
  out="$(env "$@" PATH="$work/bin:$PATH" STUB_DIR="$STUB_DIR" MGMT_URL=http://stub SERVICE_CATALOG_URL=http://sc "$script" 2>&1)" || rc=$?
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
expect create 'created offering "Fiber Internet 500 Installed" (installed-offering-id)'
expect create 'created category "Devices" (devices-id)'
expect create 'created offering "Wifi 6 Router" (offering-id)'
expect create 'done: category=category-id fiber=fiber-id specification=specification-id offering=offering-id installed-offering=installed-offering-id router-offering=offering-id'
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

# --- the router offering: a Device with a recurring rental and a taxed one_time fee in its own category, linked to
# RFS_CPE with the existing PO_WIFI6_ROUTER link kept (the PATCH replaces the whole list) ---
router="$(jq -c 'select(.routing_key == "cmd.catalog.offering.create") | .payload | fromjson | select(.name == "Wifi 6 Router")' "$STUB_DIR/published")"
[ -n "$router" ] || fail "router offering not created"
[ "$(jq -c '.categoryIds' <<<"$router")" = '["devices-id"]' ] || fail "router categoryIds: $router"
[ "$(jq -r '[.isSellable, .lifecycleStatus] | join(",")' <<<"$router")" = 'true,Active' ] || fail "router not Active+sellable: $router"
[ "$(jq -c '[.productOfferingPrice[] | [.priceType, .price.value, .price.unit, .tax]]' <<<"$router")" = '[["recurring",4.9,"EUR",null],["one_time",79,"EUR",[{"taxCategory":"reduced"}]]]' ] || fail "router price: $router"
expect create 'linked offering offering-id to RFS_CPE'
[ "$(wc -l <"$STUB_DIR/patched")" = 1 ] || fail "router link: expected one PATCH: $(cat "$STUB_DIR/patched")"
[ "$(jq -c . "$STUB_DIR/patched")" = '{"productOffering":[{"id":"PO_WIFI6_ROUTER"},{"id":"offering-id"}]}' ] || fail "router link body: $(cat "$STUB_DIR/patched")"
grep -q '^PATCH http://sc/tmf-api/serviceCatalogManagement/v4/serviceSpecification/RFS_CPE$' "$STUB_DIR/calls" || fail "router link URL: $(grep PATCH "$STUB_DIR/calls")"

# --- the Fiber offerings: both linked to CFS_HSI (the migration's PO_FIBER_* links kept, the PATCH replaces the list) ---
expect create 'linked offering offering-id to CFS_HSI'
expect create 'linked offering installed-offering-id to CFS_HSI'
[ "$(wc -l <"$STUB_DIR/patched-CFS_HSI")" = 2 ] || fail "fiber link: expected two PATCHes: $(cat "$STUB_DIR/patched-CFS_HSI")"
[ "$(jq -c . "$STUB_DIR/patched-CFS_HSI" | tail -n1)" = '{"productOffering":[{"id":"PO_FIBER_1G_BUNDLE"},{"id":"PO_FIBER_SERVICE"},{"id":"offering-id"},{"id":"installed-offering-id"}]}' ] || fail "fiber link body: $(cat "$STUB_DIR/patched-CFS_HSI")"
grep -q '^PATCH http://sc/tmf-api/serviceCatalogManagement/v4/serviceSpecification/CFS_HSI$' "$STUB_DIR/calls" || fail "fiber link URL: $(grep PATCH "$STUB_DIR/calls")"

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
  STUB_LISTS_category='[{"id":"c1","name":"Other"},{"id":"c2","name":"Internet"},{"id":"c3","name":"Fiber"},{"id":"c4","name":"Devices"}]' \
  STUB_LISTS_specification='[{"id":"s1","name":"Fiber Internet 1000"},{"id":"s2","name":"Fiber Internet 500 Installed"},{"id":"s3","name":"Wifi 6 Router"}]' \
  STUB_LISTS_offering='[{"id":"o1","name":"Fiber Internet 1000"},{"id":"o2","name":"Fiber Internet 500 Installed"},{"id":"o3","name":"Wifi 6 Router"}]' \
  STUB_SC_SPEC='{"id":"RFS_CPE","productOffering":[{"id":"PO_WIFI6_ROUTER"},{"id":"o3"}]}' \
  STUB_SC_CFS='{"id":"CFS_HSI","productOffering":[{"id":"PO_FIBER_1G_BUNDLE"},{"id":"o1"},{"id":"o2"}]}'
[ "$rc" = 0 ] || fail "exists: rc=$rc: $out"
expect exists 'category "Internet" already exists (c2)'
expect exists 'offering "Fiber Internet 500 Installed" already exists (o2)'
expect exists 'done: category=c2 fiber=c3 specification=s1 offering=o1 installed-offering=o2 router-offering=o3'
expect exists 'offering o3 already linked to RFS_CPE'
expect exists 'offering o1 already linked to CFS_HSI'
expect exists 'offering o2 already linked to CFS_HSI'
if grep -q 'cmd.catalog' "$STUB_DIR/published"; then fail "exists: created something"; fi
for f in "$STUB_DIR"/patched*; do [ ! -e "$f" ] || fail "exists: re-linked an already linked offering (a second link is a 409): $f: $(cat "$f")"; done

# --- partial state (the original offering seeded by an older run): only the new entities are created ---
run partial \
  STUB_LISTS_category='[{"id":"c2","name":"Internet"},{"id":"c3","name":"Fiber"}]' \
  STUB_LISTS_specification='[{"id":"s1","name":"Fiber Internet 1000"}]' \
  STUB_LISTS_offering='[{"id":"o1","name":"Fiber Internet 1000"}]'
[ "$rc" = 0 ] || fail "partial: rc=$rc: $out"
expect partial 'offering "Fiber Internet 1000" already exists (o1)'
expect partial 'created offering "Fiber Internet 500 Installed"'
[ "$(grep -c 'cmd.catalog' "$STUB_DIR/published")" = 5 ] || fail "partial: expected 5 creates (installed spec + offering, Devices, router spec + offering): $(cat "$STUB_DIR/published")"

# --- router link: an empty or missing list is filled, other links are kept, a retry waits for
# the service catalog, an unreachable one or a refused PATCH (409) fails the seed ---
run link_empty STUB_SC_SPEC='{"id":"RFS_CPE"}'
[ "$rc" = 0 ] || fail "link_empty: rc=$rc: $out"
[ "$(jq -c . "$STUB_DIR/patched")" = '{"productOffering":[{"id":"offering-id"}]}' ] || fail "link_empty body: $(cat "$STUB_DIR/patched")"
run link_other STUB_SC_SPEC='{"id":"RFS_CPE","productOffering":[{"id":"a"},{"id":"b","href":"x"}]}'
[ "$(jq -c . "$STUB_DIR/patched")" = '{"productOffering":[{"id":"a"},{"id":"b","href":"x"},{"id":"offering-id"}]}' ] || fail "link_other body: $(cat "$STUB_DIR/patched")"
run link_wait STUB_SC_DOWN=2
[ "$rc" = 0 ] || fail "link_wait: rc=$rc: $out"
[ "$(cat "$STUB_DIR/sc-gets")" = 5 ] || fail "link_wait: expected 5 GETs (2 retried, 3 links): $(cat "$STUB_DIR/sc-gets")"
run link_down STUB_SC_DOWN=1000 SEED_TIMEOUT=0
[ "$rc" != 0 ] || fail "link_down: expected failure"
expect link_down 'service catalog not reachable'
run link_409 STUB_PATCH_FAIL=1
[ "$rc" != 0 ] || fail "link_409: expected failure"
expect link_409 'linking offering offering-id to RFS_CPE failed'

# --- Fiber link: a missing list is filled, an offering linked by an earlier run is not linked again
# (only the other is), a refused PATCH fails the seed ---
run fiber_empty STUB_SC_CFS='{"id":"CFS_HSI"}'
[ "$rc" = 0 ] || fail "fiber_empty: rc=$rc: $out"
[ "$(jq -c . "$STUB_DIR/patched-CFS_HSI" | head -n1)" = '{"productOffering":[{"id":"offering-id"}]}' ] || fail "fiber_empty body: $(cat "$STUB_DIR/patched-CFS_HSI")"
run fiber_half \
  STUB_LISTS_offering='[{"id":"o1","name":"Fiber Internet 1000"},{"id":"o2","name":"Fiber Internet 500 Installed"}]' \
  STUB_LISTS_category='[{"id":"c2","name":"Internet"},{"id":"c3","name":"Fiber"},{"id":"c4","name":"Devices"}]' \
  STUB_LISTS_specification='[{"id":"s1","name":"Fiber Internet 1000"},{"id":"s2","name":"Fiber Internet 500 Installed"},{"id":"s3","name":"Wifi 6 Router"}]' \
  STUB_SC_CFS='{"id":"CFS_HSI","productOffering":[{"id":"PO_FIBER_1G_BUNDLE"},{"id":"o1"}]}'
expect fiber_half 'offering o1 already linked to CFS_HSI'
expect fiber_half 'linked offering o2 to CFS_HSI'
[ "$(jq -c . "$STUB_DIR/patched-CFS_HSI")" = '{"productOffering":[{"id":"PO_FIBER_1G_BUNDLE"},{"id":"o1"},{"id":"o2"}]}' ] || fail "fiber_half body: $(cat "$STUB_DIR/patched-CFS_HSI")"
run fiber_409 STUB_PATCH_FAIL=1 STUB_PATCH_FAIL_ON=CFS_HSI
[ "$rc" != 0 ] || fail "fiber_409: expected failure"
expect fiber_409 'linking offering offering-id to CFS_HSI failed'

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
[ "$(cat "$STUB_DIR/publishes")" -le 25 ] || fail "unrouted: busy-looped: $(cat "$STUB_DIR/publishes") publishes"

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
