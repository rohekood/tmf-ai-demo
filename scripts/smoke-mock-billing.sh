#!/usr/bin/env bash
# Smoke: the compose-built mock-billing answers cmd.payment.transaction.authorize on both
# paths. Needs `docker compose up -d --build rabbitmq mock-billing` and the RabbitMQ
# management API (default http://localhost:15672, guest/guest; override with MGMT_URL).
# Publishes one approved (amount 10) and one declined (amount 5000) command through
# ex.domain.order, collects the events in a throwaway queue and asserts the outcomes.
set -euo pipefail

mgmt="${MGMT_URL:-http://localhost:15672}"
auth="${MGMT_AUTH:-guest:guest}"
exchange="ex.domain.order"
queue="smoke.mock-billing.$$"
api() { curl -fsS -u "$auth" -H 'content-type: application/json' "$@"; }

cleanup() { api -X DELETE "$mgmt/api/queues/%2F/$queue" >/dev/null 2>&1 || true; }
trap cleanup EXIT

api -X PUT "$mgmt/api/queues/%2F/$queue" -d '{"durable":false,"auto_delete":false}' >/dev/null
api -X POST "$mgmt/api/bindings/%2F/e/$exchange/q/$queue" -d '{"routing_key":"evt.payment.transaction.#"}' >/dev/null

publish() { # sagaId amount
  local body
  body="$(jq -nc --arg s "$1" --argjson a "$2" '{sagaId:$s,amount:$a}')"
  jq -nc --arg p "$body" '{properties:{content_type:"application/json"},routing_key:"cmd.payment.transaction.authorize",payload:$p,payload_encoding:"string"}' |
    api -X POST "$mgmt/api/exchanges/%2F/$exchange/publish" -d @- | jq -e '.routed == true' >/dev/null
}
publish smoke-approved 10
publish smoke-declined 5000

# Poll until both events arrived (the mock consumes asynchronously).
msgs=""
for _ in $(seq 1 30); do
  got="$(api -X POST "$mgmt/api/queues/%2F/$queue/get" -d '{"count":10,"ackmode":"ack_requeue_true","encoding":"auto"}')"
  if [ "$(jq length <<<"$got")" -ge 2 ]; then msgs="$got"; break; fi
  sleep 1
done
[ -n "$msgs" ] || { echo "FAIL: timed out waiting for mock-billing replies" >&2; exit 1; }

check() { # sagaId routingKey
  jq -e --arg s "$1" --arg k "$2" 'any(.[]; .routing_key == $k and (.payload | fromjson | .sagaId) == $s)' <<<"$msgs" >/dev/null ||
    { echo "FAIL: expected $2 for $1, got: $(jq -c '[.[] | {routing_key, payload}]' <<<"$msgs")" >&2; exit 1; }
  echo "ok: $1 -> $2"
}
check smoke-approved evt.payment.transaction.authorized
check smoke-declined evt.payment.transaction.declined
