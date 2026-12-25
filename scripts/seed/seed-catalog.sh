#!/usr/bin/env bash
# Seeds the demo product catalog through the product-catalog-management RPC API, so the
# domain rules run and the outbox events fire (the cart's price sync and qualification read
# the offering like any other). Talks AMQP only through the RabbitMQ management HTTP API
# (publish with reply_to, read the reply from a throwaway queue), the same technique as
# scripts/smoke-mock-billing.sh.
#
# Seeds: categories "Internet" and "Fiber", specification "Fiber Internet 1000" and one Active,
# sellable, priced offering "Fiber Internet 1000" in both categories, referenced by id
# (qualification resolves the category name it is given, "Fiber" by default, to that id), and
# "Fiber Internet 500 Installed" (own specification, same categories): 29.90 EUR/month plus a
# one_time 99.00 EUR install fee with tax category "reduced".
#
# Idempotent: every entity is looked up by exact name first and created only when missing.
# Opt out with SEED_CATALOG=false (the compose service then exits 0 at once).
#
# Signals: TERM and INT delete the reply queue and exit 143/130 (after the request in flight
# ends, at most one rpc wait); a SIGKILL is covered by the queue's x-expires.
#
# Concurrency: do not run two seeds against the same RabbitMQ at once. Each entity is looked
# up and then created (check-then-create), so two racing runs can both miss and create a
# duplicate. The compose `catalog-seed` service is one-shot and runs once per `up`; if you
# start extra runs by hand (docker compose run catalog-seed), wait for the first to finish.
#
# Environment: MGMT_URL (default http://rabbitmq:15672), MGMT_AUTH (guest:guest),
# SEED_TIMEOUT seconds to wait for the catalog service (default 120).
set -euo pipefail
# Command substitutions (ensure, lookup) must fail the script too, not swallow errors.
shopt -s inherit_errexit

if [ "${SEED_CATALOG:-true}" = "false" ]; then
  echo "seed-catalog: SEED_CATALOG=false, skipping"
  exit 0
fi

mgmt="${MGMT_URL:-http://rabbitmq:15672}"
auth="${MGMT_AUTH:-guest:guest}"
timeout="${SEED_TIMEOUT:-120}"
exchange="catalog_events"
vhost="%2F"
queue="seed.catalog.$$"
# new_corr prints a fresh random correlation id. The catalog derives an entity id from it, so
# two creates (in one run or across runs) must never share one. $$ and a counter are not
# enough: $$ repeats across container starts (often the same low PID), and rpc runs in a
# command substitution, so a counter incremented there never reaches the parent shell. The
# kernel uuid is always there; the fallback mixes the clock and $RANDOM without /proc.
new_corr() { echo "seed-$(cat /proc/sys/kernel/random/uuid 2>/dev/null || echo "$(date +%s%N)-$RANDOM-$RANDOM")"; }

api() { curl -fsS -u "$auth" -H 'content-type: application/json' "$@"; }
log() { echo "seed-catalog: $*"; }

cleanup() { api -X DELETE "$mgmt/api/queues/$vhost/$queue" >/dev/null 2>&1 || true; }
trap cleanup EXIT
# EXIT does not run for an unhandled TERM/INT: exit explicitly (128+signal) so it does.
trap 'exit 143' TERM
trap 'exit 130' INT

# Wait for the management API (RabbitMQ healthy) and create the reply queue. x-expires (10
# minutes idle) removes it even when the seed is SIGKILLed and no trap can run.
deadline=$((SECONDS + timeout))
until api -X PUT "$mgmt/api/queues/$vhost/$queue" -d '{"durable":false,"auto_delete":false,"arguments":{"x-expires":600000}}' >/dev/null 2>&1; do
  [ "$SECONDS" -lt "$deadline" ] || { echo "seed-catalog: RabbitMQ management API not reachable at $mgmt" >&2; exit 1; }
  sleep 2
done

# rpc <routing-key> <json-body> <wait-seconds>: publishes and prints the reply body.
# Returns 1 when no reply arrives in time.
rpc() {
  local key="$1" body="$2" wait="$3" corr got end
  corr="$(new_corr)"
  jq -nc --arg k "$key" --arg p "$body" --arg q "$queue" --arg c "$corr" \
    '{properties:{content_type:"application/json",reply_to:$q,correlation_id:$c},routing_key:$k,payload:$p,payload_encoding:"string"}' |
    api -X POST "$mgmt/api/exchanges/$vhost/$exchange/publish" -d @- | jq -e '.routed == true' >/dev/null || return 1
  end=$((SECONDS + wait))
  while [ "$SECONDS" -lt "$end" ]; do
    got="$(api -X POST "$mgmt/api/queues/$vhost/$queue/get" -d '{"count":10,"ackmode":"ack_requeue_false","encoding":"auto"}')"
    if jq -e --arg c "$corr" 'any(.[]; .properties.correlation_id == $c)' <<<"$got" >/dev/null; then
      jq -r --arg c "$corr" 'first(.[] | select(.properties.correlation_id == $c)) | .payload' <<<"$got"
      return 0
    fi
    sleep 1
  done
  return 1
}

# lookup <list-routing-key> <name>: prints the id of the entity with that exact name (empty
# when absent). Retries until the catalog service answers, so it doubles as the readiness wait.
lookup() {
  local reply
  until reply="$(rpc "$1" '{}' 5)"; do
    [ "$SECONDS" -lt "$deadline" ] || { echo "seed-catalog: catalog service did not answer $1" >&2; return 1; }
    # rpc fails fast on an unrouted publish (bindings not declared yet): do not spin on the API.
    sleep 2
  done
  jq -r --arg n "$2" 'if type == "array" then (map(select(.name == $n)) | first | .id // empty) else error("unexpected reply: \(.)") end' <<<"$reply"
}

# ensure <entity> <list-key> <create-key> <name> <create-json>: prints the entity id.
ensure() {
  local entity="$1" list_key="$2" create_key="$3" name="$4" body="$5" id reply
  id="$(lookup "$list_key" "$name")"
  if [ -n "$id" ]; then
    log "$entity \"$name\" already exists ($id)" >&2
    echo "$id"
    return 0
  fi
  reply="$(rpc "$create_key" "$body" 30)" || { echo "seed-catalog: no reply creating $entity \"$name\"" >&2; return 1; }
  id="$(jq -r '.id // empty' <<<"$reply")"
  [ -n "$id" ] || { echo "seed-catalog: creating $entity \"$name\" failed: $reply" >&2; return 1; }
  log "created $entity \"$name\" ($id)" >&2
  echo "$id"
}

category_id="$(ensure category query.catalog.category.list cmd.catalog.category.create Internet \
  '{"name":"Internet","description":"Internet access offerings","isRoot":true,"lifecycleStatus":"Active"}')"

fiber_id="$(ensure category query.catalog.category.list cmd.catalog.category.create Fiber \
  '{"name":"Fiber","description":"Fiber access offerings","isRoot":true,"lifecycleStatus":"Active"}')"

spec_id="$(ensure specification query.catalog.specification.list cmd.catalog.specification.create "Fiber Internet 1000" \
  '{"name":"Fiber Internet 1000","productNumber":"FIBER-1000","description":"1 Gbit/s symmetric fiber access","lifecycleStatus":"Active"}')"

offering_body="$(jq -nc --arg spec "$spec_id" --arg cat "$category_id" --arg fiber "$fiber_id" '{
  name: "Fiber Internet 1000",
  description: "1 Gbit/s symmetric fiber internet",
  isBundle: false,
  isSellable: true,
  lifecycleStatus: "Active",
  productSpecId: $spec,
  categoryIds: [$cat, $fiber],
  productOfferingPrice: [{id: "fiber-1000-monthly", priceType: "recurring", unitOfMeasure: "month", price: {value: 49.9, unit: "EUR"}}]
}')"
offering_id="$(ensure offering query.catalog.offering.list cmd.catalog.offering.create "Fiber Internet 1000" "$offering_body")"

# An offering with an install fee: a recurring monthly price next to a one_time fee. The fee
# carries the tax category "reduced" (a key of Pricing's PRICING_TAX_RATES, 0.10 in compose),
# while the monthly price has none and is taxed at Pricing's default rate, so the two VAT
# amounts differ visibly. The offering sits in the same categories as the first one, which is
# what makes it qualify and orderable (qualification resolves offerings by category).
installed_spec_id="$(ensure specification query.catalog.specification.list cmd.catalog.specification.create "Fiber Internet 500 Installed" \
  '{"name":"Fiber Internet 500 Installed","productNumber":"FIBER-500-INST","description":"500 Mbit/s symmetric fiber access with installation","lifecycleStatus":"Active"}')"

installed_body="$(jq -nc --arg spec "$installed_spec_id" --arg cat "$category_id" --arg fiber "$fiber_id" '{
  name: "Fiber Internet 500 Installed",
  description: "500 Mbit/s symmetric fiber internet with a one-time installation fee",
  isBundle: false,
  isSellable: true,
  lifecycleStatus: "Active",
  productSpecId: $spec,
  categoryIds: [$cat, $fiber],
  productOfferingPrice: [
    {id: "fiber-500-monthly", priceType: "recurring", unitOfMeasure: "month", price: {value: 29.9, unit: "EUR"}},
    {id: "fiber-500-install", priceType: "one_time", price: {value: 99, unit: "EUR"}, tax: [{taxCategory: "reduced"}]}
  ]
}')"
installed_offering_id="$(ensure offering query.catalog.offering.list cmd.catalog.offering.create "Fiber Internet 500 Installed" "$installed_body")"

log "done: category=$category_id fiber=$fiber_id specification=$spec_id offering=$offering_id installed-offering=$installed_offering_id"
