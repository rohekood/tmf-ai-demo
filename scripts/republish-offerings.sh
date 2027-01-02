#!/usr/bin/env bash
# Asks the product catalog to re-emit evt.catalog.offering.updated for its stored offerings
# (cmd.catalog.offering.republish, docs in services/product-catalog-management/docs/ARCHITECTURE.md),
# so a replica deployed after the offerings (Pricing's usage prices, services/pricing/docs/
# ARCHITECTURE.md s.3a) fills from the events it missed. Each offering is stamped with a fresh
# lastUpdate and changes in no other way; the run is safe to repeat.
#
# Usage: scripts/republish-offerings.sh [--usage-prices-only]
#   --usage-prices-only  republish only the offerings that have a usage price (what Pricing needs)
#
# Talks AMQP through the RabbitMQ management HTTP API (publish with reply_to, read the reply from a
# throwaway queue), the technique of scripts/seed/seed-catalog.sh. Environment: MGMT_URL (default
# http://rabbitmq:15672), MGMT_AUTH (guest:guest), REPUBLISH_TIMEOUT seconds to wait for the
# catalog's reply (default 150; a large catalog takes a while). Prints the reply, {"republished":N};
# exits 1 on an unrouted command, no reply in time, or an error reply.
set -euo pipefail

body='{}'
case "${1:-}" in
  "") ;;
  --usage-prices-only) body='{"usagePricesOnly":true}' ;;
  *) echo "usage: $0 [--usage-prices-only]" >&2; exit 2 ;;
esac

mgmt="${MGMT_URL:-http://rabbitmq:15672}"
auth="${MGMT_AUTH:-guest:guest}"
timeout="${REPUBLISH_TIMEOUT:-150}"
vhost="%2F"
queue="republish.offerings.$$"
corr="republish-$(cat /proc/sys/kernel/random/uuid 2>/dev/null || echo "$(date +%s%N)-$RANDOM")"

api() { curl -fsS -u "$auth" -H 'content-type: application/json' "$@"; }
trap 'api -X DELETE "$mgmt/api/queues/$vhost/$queue" >/dev/null 2>&1 || true' EXIT
trap 'exit 143' TERM
trap 'exit 130' INT

# x-expires removes the reply queue even if this script is SIGKILLed.
api -X PUT "$mgmt/api/queues/$vhost/$queue" -d '{"durable":false,"auto_delete":false,"arguments":{"x-expires":600000}}' >/dev/null ||
  { echo "republish-offerings: RabbitMQ management API not reachable at $mgmt" >&2; exit 1; }

jq -nc --arg p "$body" --arg q "$queue" --arg c "$corr" \
  '{properties:{content_type:"application/json",reply_to:$q,correlation_id:$c},routing_key:"cmd.catalog.offering.republish",payload:$p,payload_encoding:"string"}' |
  api -X POST "$mgmt/api/exchanges/$vhost/catalog_events/publish" -d @- | jq -e '.routed == true' >/dev/null ||
  { echo "republish-offerings: the command was not routed (is the catalog's queue bound on catalog_events?)" >&2; exit 1; }

end=$((SECONDS + timeout))
while [ "$SECONDS" -lt "$end" ]; do
  got="$(api -X POST "$mgmt/api/queues/$vhost/$queue/get" -d '{"count":10,"ackmode":"ack_requeue_false","encoding":"auto"}')"
  if jq -e --arg c "$corr" 'any(.[]; .properties.correlation_id == $c)' <<<"$got" >/dev/null; then
    reply="$(jq -r --arg c "$corr" 'first(.[] | select(.properties.correlation_id == $c)) | .payload' <<<"$got")"
    echo "$reply"
    jq -e 'has("republished")' <<<"$reply" >/dev/null || { echo "republish-offerings: the catalog refused: $reply" >&2; exit 1; }
    exit 0
  fi
  sleep 1
done
echo "republish-offerings: no reply within ${timeout}s (the catalog may still be working; the events are written as it goes)" >&2
exit 1
