#!/usr/bin/env bash
# Smoke: the compose-built mock-billing answers cmd.payment.transaction.authorize on both
# paths. Publishes one approved (amount 10) and one declined (amount 5000) command through
# ex.domain.order, collects the events in a throwaway queue and asserts the outcomes.
#
# Prerequisites:
#   - `curl` and `jq` on PATH (the script uses nothing else beyond bash and coreutils).
#   - A running stack: `docker compose --profile mock-billing up -d --build rabbitmq mock-billing`
#     (mock-billing is opt-in since account-payment became the saga's payment provider; do not
#     run it next to account-payment's saga consumer: that one answers the same commands).
#   - A reachable RabbitMQ management API (compose publishes it on port 15672).
#
# Environment:
#   MGMT_URL   management API base URL (default http://localhost:15672). From a devcontainer
#              talking to the host's rootless Podman, published ports are not reachable on
#              localhost: use MGMT_URL=http://host.containers.internal:15672
#   MGMT_AUTH  user:password for the management API (default guest:guest)
#
# Exit status is 0 when both outcomes were seen, non-zero otherwise. The throwaway queue is
# deleted on every exit path.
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
