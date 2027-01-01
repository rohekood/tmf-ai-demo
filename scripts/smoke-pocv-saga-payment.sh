#!/usr/bin/env bash
# Smoke: drive a REAL checkout saga through the PAYMENT step of the compose stack, for both
# outcomes of the payment, and assert what the saga does with each.
#
#   authorized  a cart priced below the payment provider's decline threshold (1000, gross of VAT) checks
#               out: pocv checks the inventory (resource-allocation), payment is authorized (account-payment,
#               against the customer's billing account, which it creates from the customer-created
#               event; or the mock-billing stand-in, see below), Order Management creates the order
#               and the saga ends COMPLETED with that orderId.
#   declined    a cart priced above the threshold checks out: payment is declined, pocv
#               compensates (releases the inventory, resource-allocation confirms) and the saga ends
#               FAILED; no order is created.
#
# Not covered here: a checkout whose resource pool is exhausted (refused at the INVENTORY step with
# InsufficientCapacity before any payment, saga FAILED). Draining a pool needs the resource-allocation
# REST API and a bearer token, which this AMQP-only script does not use; tests/e2e
# Test3b_UnhappyPath_PoolExhausted_CheckoutRefusedBeforePayment is the only cover of that path.
#
# Unlike smoke-mock-billing.sh (which feeds mock-billing synthetic sagaIds), every step here is
# the real service: shopping-cart + pricing price a cart, pocv runs the saga, Order Management
# stores the order. The script plays only the BFF and the customer service: it creates an
# offering through the product catalog's command (cmd.catalog.offering.create, so the catalog
# holds it and the Product Configurator accepts it), announces a customer, adds the offering to a cart,
# and publishes cmd.order.checkout.submit with a saga id it generated and a mock payment method
# token (tok_mock_*; the PAYMENT step fails PaymentMethodMissing without one). It observes the saga
# through the events on ex.domain.order (evt.order.saga.status.changed and the provider replies)
# collected in a throwaway queue.
#
# Prerequisites:
#   - `curl` and `jq` on PATH, plus `uuidgen` or a Linux /proc (the script uses nothing else
#     beyond bash and coreutils).
#   - A running stack with the services of the saga:
#       docker compose up -d --build rabbitmq postgres pocv resource-allocation account-payment \
#         order-management shopping-cart pricing product-catalog-management product-configurator
#     (a fresh postgres volume, so scripts/db-init.sql created every database). To run it against the
#     mock-billing stand-in instead: SAGA_PAYMENT_CONSUMER=false docker compose --profile mock-billing
#     up -d --build ... mock-billing (account-payment's saga consumer off, or every command gets two
#     answers).
#   - A reachable RabbitMQ management API (compose publishes it on port 15672).
#
# Environment:
#   MGMT_URL              management API base URL (default http://localhost:15672). From a
#                         devcontainer talking to the host's rootless Podman, published ports are
#                         not reachable on localhost: use MGMT_URL=http://host.containers.internal:15672
#   MGMT_AUTH             user:password for the management API (default guest:guest)
#   ORDER_MANAGEMENT_URL  optional Order Management base URL (compose publishes it on
#                         127.0.0.1:8084). When set, the script also reads the order back over
#                         the TMF622 API and asserts it belongs to the saga. When unset that
#                         extra check is skipped (the saga's COMPLETED event already carries the
#                         orderId Order Management replied with).
#   ORDER_MANAGEMENT_TOKEN  bearer token for that read (scope order:read:any), required with
#                         ORDER_MANAGEMENT_URL: the API answers 401 without one. With the dev-auth
#                         profile mint it at the local issuer, e.g.
#                         curl -s -d grant_type=client_credentials -d client_id=smoke \
#                           -d scope=order:read:any http://localhost:9000/token | jq -r .access_token
#   SAGA_TIMEOUT_SECS     how long to wait for each saga outcome (default 60)
#
# Exit status is 0 when both outcomes were seen, non-zero otherwise. The throwaway queue is
# deleted on every exit path.
set -euo pipefail

mgmt="${MGMT_URL:-http://localhost:15672}"
auth="${MGMT_AUTH:-guest:guest}"
om_url="${ORDER_MANAGEMENT_URL:-}"
om_token="${ORDER_MANAGEMENT_TOKEN:-}"
wait_secs="${SAGA_TIMEOUT_SECS:-60}"
queue="smoke.pocv-saga.$$"
user="auth0|smoke-saga"
api() { curl -fsS -u "$auth" -H 'content-type: application/json' "$@"; }
fail() { echo "FAIL: $*" >&2; exit 1; }
[ -z "$om_url" ] || [ -n "$om_token" ] || fail "ORDER_MANAGEMENT_TOKEN is required with ORDER_MANAGEMENT_URL: Order Management answers 401 without a bearer token"

cleanup() { api -X DELETE "$mgmt/api/queues/%2F/$queue" >/dev/null 2>&1 || true; }
trap cleanup EXIT

new_uuid() { uuidgen 2>/dev/null || cat /proc/sys/kernel/random/uuid; }

bind() { # exchange routingKey: binds the throwaway queue to the exchange
  api -X POST "$mgmt/api/bindings/%2F/e/$1/q/$queue" -d "$(jq -nc --arg k "$2" '{routing_key:$k}')" >/dev/null
}

publish() { # exchange routingKey payloadJson [attempts]: retried while the exchange has no binding yet
  local body
  body="$(jq -nc --arg k "$2" --arg p "$3" --arg u "$user" \
    '{properties:{content_type:"application/json",headers:{"X-User-ID":$u}},routing_key:$k,payload:$p,payload_encoding:"string"}')"
  for _ in $(seq 1 "${4:-30}"); do
    if api -X POST "$mgmt/api/exchanges/%2F/$1/publish" -d "$body" | jq -e '.routed == true' >/dev/null; then return 0; fi
    sleep 1
  done
  fail "$2 was not routed to any queue on $1 (is the stack up?)"
}

# await <jq filter over the collected messages> <description>: polls the throwaway queue (messages
# are requeued, so every poll sees all of them) until the filter holds, and leaves the messages
# in $msgs.
msgs="[]"
await() {
  local deadline=$((SECONDS + wait_secs))
  while [ "$SECONDS" -lt "$deadline" ]; do
    msgs="$(api -X POST "$mgmt/api/queues/%2F/$queue/get" -d '{"count":200,"ackmode":"ack_requeue_true","encoding":"auto"}')"
    if jq -e "$1" <<<"$msgs" >/dev/null; then return 0; fi
    sleep 1
  done
  fail "timed out after ${wait_secs}s waiting for $2; got: $(jq -c '[.[] | {routing_key, payload}]' <<<"$msgs")"
}

# Every event of this saga: .payload is JSON text, parsed per message. The inventory reserved
# event carries the saga id as orderId (docs/interfaces/inventory.json), every other one as sagaId.
saga_events() { # sagaId -> jq expression selecting the saga's messages
  printf '[.[] | select((.payload | fromjson | (.sagaId // .orderId)) == "%s")]' "$1"
}

api -X PUT "$mgmt/api/queues/%2F/$queue" -d '{"durable":false,"auto_delete":false}' >/dev/null
bind ex.domain.order evt.order.saga.status.changed
bind ex.domain.order 'evt.payment.transaction.#'
bind ex.domain.order 'evt.inventory.resource.#'
bind ex.domain.order 'evt.order.management.#'
bind ex.domain.commerce evt.cart.session.priced

# create_offering <name> <price>: creates an Active, sellable offering with one recurring price
# through cmd.catalog.offering.create (the reply, on the throwaway queue, carries its id) and prints the id.
create_offering() {
  local corr body
  corr="$(new_uuid)"
  body="$(jq -nc --arg n "$1" --argjson p "$2" \
    '{name:$n,description:"Saga smoke offering",isBundle:false,isSellable:true,lifecycleStatus:"Active",productOfferingPrice:[{id:"p1",priceType:"recurring",unitOfMeasure:"month",price:{unit:"EUR",value:$p}}]}')"
  api -X POST "$mgmt/api/exchanges/%2F/catalog_events/publish" -d "$(jq -nc --arg q "$queue" --arg c "$corr" --arg p "$body" \
    '{properties:{content_type:"application/json",reply_to:$q,correlation_id:$c},routing_key:"cmd.catalog.offering.create",payload:$p,payload_encoding:"string"}')" |
    jq -e '.routed == true' >/dev/null || fail "cmd.catalog.offering.create was not routed (is product-catalog-management up?)"
  await "any(.[]; .properties.correlation_id == \"$corr\")" "the catalog to answer the creation of $1" >&2
  jq -r --arg c "$corr" '[.[] | select(.properties.correlation_id == $c)][0].payload | fromjson | .id // empty' <<<"$msgs" | grep . ||
    fail "the catalog did not create the offering $1: $(jq -c --arg c "$corr" '[.[] | select(.properties.correlation_id == $c)][0].payload' <<<"$msgs")"
}

# checkout <name> <list price>: prices a one-item cart through shopping-cart and pricing, submits
# the checkout and sets saga_id and cart_id. The unit price gets the pricing service's VAT on top
# (24% in compose), which is what the payment command carries.
checkout() {
  local name="$1" price="$2" offering customer
  offering="$(new_uuid)"
  customer="$(new_uuid)"
  cart_id="$(new_uuid)"
  saga_id="$(new_uuid)"
  # The Product Configurator (asked by the cart since #779) reads the offering from the product catalog,
  # so an offering announced only by an event is refused: create it through the catalog's command, which
  # stores it and announces it (evt.catalog.offering.created) for pricing and the cart to replicate.
  offering="$(create_offering "Smoke $name" "$price")"
  # Pricing prices only carts of a customer whose tier it replicated (no tier characteristic = Standard).
  # customer.events is what Customer Management publishes to: account-payment binds it to create the
  # billing account the payment is booked on, and it forwards evt.customer.# to tmf.events (pricing).
  publish customer.events evt.customer.created "$(jq -nc --arg id "$customer" '{id:$id,name:"Smoke Customer"}')"
  publish ex.domain.commerce cmd.cart.item.add "$(jq -nc --arg c "$cart_id" --arg o "$offering" --arg u "$customer" '{cartId:$c,offeringId:$o,customerId:$u,quantity:1}')"
  # Pricing answers asynchronously; a cart still "Pricing" is never charged by the saga.
  await "any(.[]; .routing_key == \"evt.cart.session.priced\" and (.payload | fromjson | .id == \"$cart_id\" and .status != \"Pricing\" and .totalPriceAmount > 0))" "the cart $cart_id to be priced"
  echo "info: $name cart $cart_id priced $(jq -r --arg c "$cart_id" '[.[] | select(.routing_key == "evt.cart.session.priced") | .payload | fromjson | select(.id == $c)][0] | "\(.totalPriceAmount) \(.totalPriceCurrency)"' <<<"$msgs")"
  publish ex.domain.order cmd.order.checkout.submit "$(jq -nc --arg c "$cart_id" --arg s "$saga_id" '{cartId:$c,sagaId:$s,paymentMethodToken:"tok_mock_smoke"}')"
}

cart_id="" saga_id=""

# --- Authorized: the saga completes with an order ---------------------------------------------
checkout authorized 100
auth_saga="$saga_id"
sel="$(saga_events "$auth_saga")"
await "$sel | any(.[]; .routing_key == \"evt.order.saga.status.changed\" and (.payload | fromjson | .status == \"COMPLETED\"))" "saga $auth_saga to complete"
has() { jq -e "$sel | any(.[]; .routing_key == \"$1\")" <<<"$msgs" >/dev/null; }
has evt.inventory.resource.reserved || fail "authorized: no inventory reservation for $auth_saga"
has evt.payment.transaction.authorized || fail "authorized: payment was not authorized for $auth_saga"
has evt.payment.transaction.declined && fail "authorized: payment was declined for $auth_saga"
has evt.order.management.created || fail "authorized: Order Management never created the order for $auth_saga"
has evt.inventory.resource.released && fail "authorized: inventory was released for the completed saga $auth_saga"
order_id="$(jq -r "$sel | [.[] | select(.routing_key == \"evt.order.saga.status.changed\") | .payload | fromjson | select(.status == \"COMPLETED\")][0].orderId // empty" <<<"$msgs")"
[ -n "$order_id" ] || fail "authorized: the COMPLETED status event of $auth_saga carries no orderId"
reply_order="$(jq -r "$sel | [.[] | select(.routing_key == \"evt.order.management.created\") | .payload | fromjson][0].orderId" <<<"$msgs")"
[ "$order_id" = "$reply_order" ] || fail "authorized: saga orderId $order_id differs from Order Management's $reply_order"
echo "ok: $auth_saga -> payment authorized, order $order_id created, saga COMPLETED"
if [ -n "$om_url" ]; then
  curl -fsS -H "Authorization: Bearer $om_token" "$om_url/tmf-api/productOrderingManagement/v4/productOrder/$order_id" | jq -e --arg o "$order_id" '.id == $o' >/dev/null ||
    fail "authorized: Order Management does not serve order $order_id"
  echo "ok: order $order_id is served by Order Management"
fi

# --- Declined: the saga compensates and fails -------------------------------------------------
checkout declined 5000
dec_saga="$saga_id"
sel="$(saga_events "$dec_saga")"
await "$sel | any(.[]; .routing_key == \"evt.order.saga.status.changed\" and (.payload | fromjson | .status == \"FAILED\"))" "saga $dec_saga to fail"
has evt.inventory.resource.reserved || fail "declined: no inventory reservation for $dec_saga"
has evt.payment.transaction.declined || fail "declined: payment was not declined for $dec_saga"
has evt.payment.transaction.authorized && fail "declined: payment was authorized for $dec_saga"
has evt.inventory.resource.released || fail "declined: the reservation of $dec_saga was not released (no compensation)"
has evt.order.management.created && fail "declined: an order was created for $dec_saga"
jq -e "$sel | any(.[]; .routing_key == \"evt.order.saga.status.changed\" and (.payload | fromjson | .status == \"COMPENSATING\"))" <<<"$msgs" >/dev/null ||
  fail "declined: $dec_saga never reported COMPENSATING"
jq -e "$sel | any(.[]; .routing_key == \"evt.order.saga.status.changed\" and (.payload | fromjson | .status == \"COMPLETED\"))" <<<"$msgs" >/dev/null &&
  fail "declined: $dec_saga reported COMPLETED"
echo "ok: $dec_saga -> payment declined, inventory released, saga FAILED, no order"
