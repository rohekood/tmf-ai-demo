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

# Reverse pass: definitions.json objects gitops should have for a deployed service (a gitops
# rabbitmq/<service>/ folder). r.q dead-letters to r.q.dlx -> r.q.dlq; u.q has no gitops folder.
rdefs="$tmp/rdefs.json"
cat >"$rdefs" <<'JSON'
{"queues":[{"name":"r.q","durable":true,"auto_delete":false,"arguments":{"x-dead-letter-exchange":"r.q.dlx"}},
           {"name":"r.q.dlq","durable":true,"auto_delete":false,"arguments":{}},
           {"name":"u.q","durable":true,"auto_delete":false,"arguments":{"x-dead-letter-exchange":"u.q.dlx"}},
           {"name":"u.q.dlq","durable":true,"auto_delete":false,"arguments":{}}],
 "exchanges":[{"name":"ex","type":"topic","durable":true,"auto_delete":false},
              {"name":"r.q.dlx","type":"fanout","durable":true,"auto_delete":false},
              {"name":"u.q.dlx","type":"fanout","durable":true,"auto_delete":false}],
 "bindings":[{"source":"ex","destination":"r.q","destination_type":"queue","routing_key":"k"},
             {"source":"r.q.dlx","destination":"r.q.dlq","destination_type":"queue","routing_key":""},
             {"source":"u.q.dlx","destination":"u.q.dlq","destination_type":"queue","routing_key":""}]}
JSON

# reverse_case <name> <expected exit> <expected output pattern (or -)> <objects to leave out of gitops, space separated:
#   dlx dlq dlqbinding binding>
reverse_case() {
  local name="$1" want="$2" pat="$3" omit=" $4 " d="$tmp/$1/clusters/dev/release/rabbitmq/svc"
  mkdir -p "$d"
  {
    printf '%s\n' '---' 'kind: Queue' 'spec: {name: r.q, durable: true, autoDelete: false, arguments: {x-dead-letter-exchange: r.q.dlx}}'
    printf '%s\n' '---' 'kind: Exchange' 'spec: {name: ex, type: topic, durable: true, autoDelete: false}'
    case "$omit" in *" binding "*) ;; *) printf '%s\n' '---' 'kind: Binding' 'spec: {source: ex, destination: r.q, destinationType: queue, routingKey: k}' ;; esac
    case "$omit" in *" dlx "*) ;; *) printf '%s\n' '---' 'kind: Exchange' 'spec: {name: r.q.dlx, type: fanout, durable: true, autoDelete: false}' ;; esac
    case "$omit" in *" dlq "*) ;; *) printf '%s\n' '---' 'kind: Queue' 'spec: {name: r.q.dlq, durable: true, autoDelete: false}' ;; esac
    case "$omit" in *" dlqbinding "*) ;; *) printf '%s\n' '---' 'kind: Binding' 'spec: {source: r.q.dlx, destination: r.q.dlq, destinationType: queue}' ;; esac
  } >"$d/all.yaml"
  "$script" "$tmp/$name" "$rdefs" >"$tmp/$name.out" 2>&1
  local got=$?
  if [ "$got" -eq "$want" ] && { [ "$pat" = - ] || grep -q -- "$pat" "$tmp/$name.out"; }; then
    echo "ok: $name"
  else
    echo "FAIL: $name: exit $got, want $want, pattern $pat"; sed 's/^/  /' "$tmp/$name.out"
    failures=$((failures + 1))
  fi
}

reverse_case reverse-in-sync 0 - ""
reverse_case reverse-dlx-missing 1 'reverse: svc: dead-letter exchange r.q.dlx (of queue r.q)' "dlx"
reverse_case reverse-dlq-missing 1 'reverse: svc: dead-letter queue r.q.dlq (of queue r.q)' "dlq"
reverse_case reverse-dlq-binding-missing 1 'reverse: svc: binding r.q.dlx -> r.q.dlq' "dlqbinding"
reverse_case reverse-queue-binding-missing 1 'reverse: svc: binding ex -> r.q (.k.)' "binding"
reverse_case reverse-all-missing 1 '3 definitions.json object(s) missing' "dlx dlq dlqbinding"
if grep -q 'u\.q' "$tmp/reverse-all-missing.out"; then echo "FAIL: reverse-undeployed-service-not-reported"; failures=$((failures + 1)); else echo "ok: reverse-undeployed-service-not-reported"; fi

# Exchange-to-exchange bindings (destinationType exchange), both directions. Defs hold
# src.ex -> dst.ex (rk "evt.#"); gitops declares both exchanges in svc/.
edefs="$tmp/edefs.json"
cat >"$edefs" <<'JSON'
{"queues":[],
 "exchanges":[{"name":"src.ex","type":"topic","durable":true,"auto_delete":false},
              {"name":"dst.ex","type":"topic","durable":true,"auto_delete":false}],
 "bindings":[{"source":"src.ex","destination":"dst.ex","destination_type":"exchange","routing_key":"evt.#"}]}
JSON
# e2e_case <name> <expected exit> <pattern (or -)> <binding spec yaml, or empty for none>
e2e_case() {
  local name="$1" want="$2" pat="$3" bind="$4" d="$tmp/$1/clusters/dev/release/rabbitmq/svc"
  mkdir -p "$d"
  {
    printf '%s\n' '---' 'kind: Exchange' 'spec: {name: src.ex, type: topic, durable: true, autoDelete: false}'
    printf '%s\n' '---' 'kind: Exchange' 'spec: {name: dst.ex, type: topic, durable: true, autoDelete: false}'
    [ -z "$bind" ] || printf '%s\n' '---' 'kind: Binding' "spec: $bind"
  } >"$d/all.yaml"
  "$script" "$tmp/$name" "$edefs" >"$tmp/$name.out" 2>&1
  local got=$?
  if [ "$got" -eq "$want" ] && { [ "$pat" = - ] || grep -q -- "$pat" "$tmp/$name.out"; }; then
    echo "ok: $name"
  else
    echo "FAIL: $name: exit $got, want $want, pattern $pat"; sed 's/^/  /' "$tmp/$name.out"
    failures=$((failures + 1))
  fi
}
e2e_case e2e-in-sync 0 - '{source: src.ex, destination: dst.ex, destinationType: exchange, routingKey: "evt.#"}'
# Forward: gitops binding that definitions.json lacks (different routing key).
e2e_case e2e-forward-missing-from-definitions 1 'binding src.ex -> dst.ex (.evt.other.) missing from definitions.json' '{source: src.ex, destination: dst.ex, destinationType: exchange, routingKey: "evt.other"}'
# Forward: same source/destination/key but declared as a queue binding is not the exchange binding.
e2e_case e2e-forward-wrong-type 1 'missing from definitions.json' '{source: src.ex, destination: dst.ex, destinationType: queue, routingKey: "evt.#"}'
# Reverse: definitions.json binding absent from gitops.
e2e_case e2e-reverse-missing-from-gitops 1 'reverse: svc: binding src.ex -> dst.ex (.evt.#.)' ''

"$script" "$tmp/nonexistent" "$defs" >/dev/null 2>&1
if [ $? -eq 2 ]; then echo "ok: missing-dir"; else echo "FAIL: missing-dir"; failures=$((failures + 1)); fi

[ "$failures" -eq 0 ]
