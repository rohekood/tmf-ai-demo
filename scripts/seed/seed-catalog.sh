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
# Also "Wifi 6 Router" (category "Devices", own specification): a recurring 4.90 EUR/month
# rental plus a one_time 79.00 EUR fee with tax category "reduced" (like the installed offering:
# pricing reads a one_time-only offering as its recurring unit price, so a recurring price is
# needed for the fee not to land in the monthly total). The product catalog generates its id, so the seed links
# it to the service catalog's RFS_CPE (PATCH /serviceSpecification/RFS_CPE, productOffering):
# an order for the router then decomposes to an RFS_CPE service order item (order
# decomposition reads the offering to service link from the service catalog). The PATCH
# replaces the whole productOffering list, so the seed reads it, adds the id and writes the
# union back: links it already has are kept. A re-run finds the id linked and
# does nothing (the one-spec-per-offering rule would answer 409 to a second link).
# The two Fiber offerings are linked to CFS_HSI the same way (links it already has, such as the
# PO_FIBER_1G_BUNDLE and PO_FIBER_SERVICE of a database that ran the old seed migration, are kept), so order decomposition (which follows the service
# catalog's evt.service.specification.updated) decomposes Fiber orders to CFS_HSI + RFS_GPON
# without an id copied into an environment variable.
#
# Needs the service catalog specifications CFS_HSI and RFS_CPE, which no migration creates any
# more: load them first with scripts/seed/seed-reference-data.sh service-specs (compose does).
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
# SEED_TIMEOUT seconds to wait for the catalog service (default 120), SERVICE_CATALOG_URL
# (default http://service-catalog:8080) for the CFS_HSI and RFS_CPE links.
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
service_catalog="${SERVICE_CATALOG_URL:-http://service-catalog:8080}/tmf-api/serviceCatalogManagement/v4"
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

# A router offering: a Device rented monthly plus a one-time fee, in its own category so
# qualification (which resolves the "Fiber" category) does not offer it as an access line.
devices_id="$(ensure category query.catalog.category.list cmd.catalog.category.create Devices \
  '{"name":"Devices","description":"Customer premises equipment","isRoot":true,"lifecycleStatus":"Active"}')"

router_spec_id="$(ensure specification query.catalog.specification.list cmd.catalog.specification.create "Wifi 6 Router" \
  '{"name":"Wifi 6 Router","productNumber":"WIFI6-ROUTER","description":"Wifi 6 router (customer premises equipment)","lifecycleStatus":"Active"}')"

router_body="$(jq -nc --arg spec "$router_spec_id" --arg cat "$devices_id" '{
  name: "Wifi 6 Router",
  description: "Wifi 6 router shipped to the customer",
  isBundle: false,
  isSellable: true,
  lifecycleStatus: "Active",
  productSpecId: $spec,
  categoryIds: [$cat],
  productOfferingPrice: [
    {id: "wifi6-router-rental", priceType: "recurring", unitOfMeasure: "month", price: {value: 4.9, unit: "EUR"}},
    {id: "wifi6-router-fee", priceType: "one_time", price: {value: 79, unit: "EUR"}, tax: [{taxCategory: "reduced"}]}
  ]
}')"
router_offering_id="$(ensure offering query.catalog.offering.list cmd.catalog.offering.create "Wifi 6 Router" "$router_body")"

# link_offering <specification-id> <offering-id>: makes the offering a productOffering of the
# service catalog specification, keeping the links it already has (the PATCH replaces the
# list). Retries while the service catalog is not up. Not safe against a concurrent writer of
# the same specification (read, then write), like the rest of the seed.
link_offering() {
  local spec="$1" offering="$2" url="$service_catalog/serviceSpecification/$1" current body
  until current="$(curl -fsS "$url" 2>/dev/null)"; do
    [ "$SECONDS" -lt "$deadline" ] || { echo "seed-catalog: service catalog not reachable or has no $spec at $url" >&2; return 1; }
    sleep 2
  done
  if jq -e --arg o "$offering" 'any((.productOffering // [])[]; .id == $o)' <<<"$current" >/dev/null; then
    log "offering $offering already linked to $spec"
    return 0
  fi
  body="$(jq -c --arg o "$offering" '{productOffering: ((.productOffering // []) + [{id: $o}])}' <<<"$current")"
  curl -fsS -X PATCH -H 'content-type: application/merge-patch+json' -d "$body" "$url" >/dev/null ||
    { echo "seed-catalog: linking offering $offering to $spec failed (an offering links to one specification only)" >&2; return 1; }
  log "linked offering $offering to $spec"
}
link_offering CFS_HSI "$offering_id"
link_offering CFS_HSI "$installed_offering_id"
link_offering RFS_CPE "$router_offering_id"

log "done: category=$category_id fiber=$fiber_id specification=$spec_id offering=$offering_id installed-offering=$installed_offering_id router-offering=$router_offering_id"
