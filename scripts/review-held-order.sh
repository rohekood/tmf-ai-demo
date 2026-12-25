#!/usr/bin/env bash
# Approves or rejects the held order of a referred credit check (the credit referral review,
# docs/design/04_order_capture_saga.md s.7). This is the platform operator's tool: it publishes
# cmd.order.management.review (docs/interfaces/order-management.json) to ex.domain.order through the
# RabbitMQ management API, so whoever can publish to the broker can decide. There is no HTTP write
# API for it because the backends do not validate the caller's JWT yet (gap-010); the authenticated
# endpoint is the follow-up gap-025-credit-referral-review-api.
#
# Usage: review-held-order.sh <orderId> approve|reject [--reason TEXT]
#   approve  the held order resumes (TMF622 held -> inProgress) and the saga goes on: inventory, payment
#   reject   the order is rejected (held -> rejected) and the saga fails; nothing was reserved or charged
# The orderId is the held order's id: the saga's status event and GET .../productOrder carry it
# (find held orders with GET /tmf-api/productOrderingManagement/v4/productOrder, state "held").
# Repeating a decision is safe (answered already_applied); the opposite decision is a conflict that
# changes nothing. The command is fire-and-forget: the answer is evt.order.management.reviewed and the
# saga's status (GET /api/orders/saga/<sagaId>) shows the outcome.
#
# Environment:
#   RABBITMQ_MGMT_URL   management API base URL (default http://localhost:15672)
#   RABBITMQ_USER / RABBITMQ_PASSWORD   its credentials (default guest / guest, the compose broker's)
#   REVIEW_PUBLISH      the command that publishes, for tests: it gets the management API's publish
#                       request body on stdin (default: curl to RABBITMQ_MGMT_URL)
# Needs jq (the request body is built with --arg, so the reason is never spliced into JSON text).
set -euo pipefail

usage() { echo "usage: $0 <orderId> approve|reject [--reason TEXT]" >&2; exit 2; }

[ $# -ge 2 ] || usage
order="$1" action="$2"; shift 2
[[ "$order" =~ ^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$ ]] || { echo "review-held-order: orderId must be a UUID" >&2; exit 2; }
case "$action" in
  approve) decision=approved ;;
  reject) decision=rejected ;;
  *) usage ;;
esac
reason=""
while [ $# -gt 0 ]; do
  case "$1" in
    --reason) [ $# -ge 2 ] || usage; reason="$2"; shift 2 ;;
    *) usage ;;
  esac
done

command -v jq >/dev/null || { echo "review-held-order: jq is required" >&2; exit 2; }

# The command, then the management API's publish request around it (payload is a string).
cmd="$(jq -cn --arg orderId "$order" --arg decision "$decision" --arg reason "$reason" \
  '{orderId: $orderId, decision: $decision} + (if $reason == "" then {} else {reason: $reason} end)')"
request="$(jq -cn --arg payload "$cmd" \
  '{properties: {content_type: "application/json"}, routing_key: "cmd.order.management.review", payload: $payload, payload_encoding: "string"}')"

publish_default() {
  curl -fsS -u "${RABBITMQ_USER:-guest}:${RABBITMQ_PASSWORD:-guest}" -H 'content-type: application/json' \
    -X POST "${RABBITMQ_MGMT_URL:-http://localhost:15672}/api/exchanges/%2F/ex.domain.order/publish" --data-binary @-
}

if [ -n "${REVIEW_PUBLISH:-}" ]; then
  # shellcheck disable=SC2086 # REVIEW_PUBLISH is a command line, split on purpose
  answer="$(printf '%s' "$request" | $REVIEW_PUBLISH)"
else
  answer="$(printf '%s' "$request" | publish_default)"
fi
[ "$(printf '%s' "$answer" | jq -r '.routed // false')" = "true" ] || { echo "review-held-order: the broker did not route the command: $answer" >&2; exit 1; }
echo "review-held-order: $decision $order (published; the saga status shows the outcome)"
