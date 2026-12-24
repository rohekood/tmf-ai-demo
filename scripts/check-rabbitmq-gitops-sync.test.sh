#!/usr/bin/env bash
# Fixture tests for check-rabbitmq-gitops-sync.sh (plain shell, no bats).
set -uo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="$here/check-rabbitmq-gitops-sync.sh"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
failures=0

defs="$tmp/definitions.json"
cat >"$defs" <<'JSON'
{"queues":[{"name":"a.q","durable":true,"auto_delete":false,"arguments":{"x-dead-letter-exchange":"dlx"}}],
 "exchanges":[{"name":"ex","type":"topic","durable":true,"auto_delete":false}],
 "bindings":[{"source":"ex","destination":"a.q","destination_type":"queue","routing_key":"k"}]}
JSON

# run_case <name> <expected exit> <queue args yaml> <exchange type> <binding routing key>
run_case() {
  local name="$1" want="$2" args="$3" type="$4" rk="$5" d="$tmp/$1/clusters/dev/release/rabbitmq/svc"
  mkdir -p "$d"
  cat >"$d/all.yaml" <<YAML
---
kind: Queue
spec: {name: a.q, durable: true, autoDelete: false, vhost: tmf, arguments: $args}
---
kind: Exchange
spec: {name: ex, type: $type, durable: true, autoDelete: false, vhost: tmf}
---
kind: Binding
spec: {source: ex, destination: a.q, destinationType: queue, vhost: tmf, routingKey: $rk}
YAML
  "$script" "$tmp/$name" "$defs" >"$tmp/$name.out" 2>&1
  local got=$?
  if [ "$got" -ne "$want" ]; then
    echo "FAIL: $name: exit $got, want $want"; sed 's/^/  /' "$tmp/$name.out"
    failures=$((failures + 1))
  else
    echo "ok: $name"
  fi
}

run_case in-sync 0 '{x-dead-letter-exchange: dlx}' topic k
run_case queue-args-drift 1 '{}' topic k
run_case exchange-type-drift 1 '{x-dead-letter-exchange: dlx}' fanout k
run_case binding-missing 1 '{x-dead-letter-exchange: dlx}' topic other

# Quoted values, several documents in one file, and a different vhost (ignored).
q="$tmp/quoted/clusters/dev/release/rabbitmq/svc"
mkdir -p "$q"
cat >"$q/queues.yaml" <<'YAML'
---
kind: Queue
spec: {name: "a.q", durable: true, autoDelete: false, vhost: "other", arguments: {"x-dead-letter-exchange": "dlx"}}
---
kind: Exchange
spec: {name: 'ex', type: 'topic', durable: true, autoDelete: false, vhost: "other"}
---
kind: Binding
spec: {source: "ex", destination: "a.q", destinationType: "queue", vhost: "other", routingKey: "k"}
YAML
if "$script" "$tmp/quoted" "$defs" >"$tmp/quoted.out" 2>&1; then echo "ok: quoted-multidoc"; else echo "FAIL: quoted-multidoc"; sed 's/^/  /' "$tmp/quoted.out"; failures=$((failures + 1)); fi

# A gitops queue that definitions.json does not have.
m="$tmp/missing-queue/clusters/dev/release/rabbitmq/svc"
mkdir -p "$m"
printf '%s\n' '---' 'kind: Queue' 'spec: {name: b.q, durable: true, autoDelete: false, vhost: tmf}' >"$m/queues.yaml"
"$script" "$tmp/missing-queue" "$defs" >"$tmp/missing-queue.out" 2>&1
if [ $? -eq 1 ] && grep -q 'queue b.q missing' "$tmp/missing-queue.out"; then echo "ok: queue-missing-from-definitions"; else echo "FAIL: queue-missing-from-definitions"; sed 's/^/  /' "$tmp/missing-queue.out"; failures=$((failures + 1)); fi

"$script" "$tmp/nonexistent" "$defs" >/dev/null 2>&1
if [ $? -eq 2 ]; then echo "ok: missing-dir"; else echo "FAIL: missing-dir"; failures=$((failures + 1)); fi

[ "$failures" -eq 0 ]
