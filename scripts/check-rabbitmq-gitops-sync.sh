#!/usr/bin/env bash
# Compare the RabbitMQ topology in tmf-gitops (Queue/Exchange/Binding objects under
# clusters/dev/release/rabbitmq) with scripts/rabbitmq/definitions.json, the topology the
# compose broker is provisioned with. Every gitops object must exist in definitions.json with
# the same durability and arguments (queues, exchanges) or the same source, destination and
# routing key (bindings). The vhost differs on purpose (gitops "tmf", compose "/") and is
# ignored. definitions.json may hold more than gitops (services not yet deployed).
#
# Usage: check-rabbitmq-gitops-sync.sh <tmf-gitops checkout> [definitions.json]
# Needs python3 with PyYAML (exit 2 with a message when missing).
# tmf-gitops is a separate repository, so this runs locally, not in this repository's CI.
set -euo pipefail
gitops="${1:?usage: $0 <tmf-gitops checkout> [definitions.json]}"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
defs="${2:-$here/rabbitmq/definitions.json}"
dir="$gitops/clusters/dev/release/rabbitmq"
[ -d "$dir" ] || { echo "no gitops rabbitmq dir: $dir" >&2; exit 2; }
[ -f "$defs" ] || { echo "no definitions file: $defs" >&2; exit 2; }

python3 -I - "$dir" "$defs" <<'PY'
import glob, json, os, sys
try:
    import yaml
except ImportError:
    print("PyYAML is required (pip install pyyaml, or apt install python3-yaml)", file=sys.stderr)
    sys.exit(2)

dir_, defs_path = sys.argv[1:3]
defs = json.load(open(defs_path))
queues = {q["name"]: q for q in defs["queues"]}
exchanges = {e["name"]: e for e in defs["exchanges"]}
bindings = {(b["source"], b["destination"], b["destination_type"], b.get("routing_key", "")) for b in defs["bindings"]}

problems = []
for path in sorted(glob.glob(os.path.join(dir_, "*", "*.yaml"))):
    for doc in yaml.safe_load_all(open(path)):
        if not doc or doc.get("kind") not in ("Queue", "Exchange", "Binding"):
            continue
        s, rel = doc["spec"], os.path.relpath(path, dir_)
        kind = doc["kind"]
        if kind == "Queue":
            d = queues.get(s["name"])
            if d is None:
                problems.append(f"{rel}: queue {s['name']} missing from definitions.json")
            elif (d["durable"], d["auto_delete"], d.get("arguments") or {}) != (s.get("durable", True), s.get("autoDelete", False), s.get("arguments") or {}):
                problems.append(f"{rel}: queue {s['name']} differs (durable/auto_delete/arguments)")
        elif kind == "Exchange":
            d = exchanges.get(s["name"])
            if d is None:
                problems.append(f"{rel}: exchange {s['name']} missing from definitions.json")
            elif (d["type"], d["durable"], d["auto_delete"]) != (s["type"], s.get("durable", True), s.get("autoDelete", False)):
                problems.append(f"{rel}: exchange {s['name']} differs (type/durable/auto_delete)")
        else:
            key = (s["source"], s["destination"], s["destinationType"], s.get("routingKey", ""))
            if key not in bindings:
                problems.append(f"{rel}: binding {key[0]} -> {key[1]} ({key[3]!r}) missing from definitions.json")
for p in problems:
    print(p)
if problems:
    print(f"{len(problems)} gitops object(s) not matched by definitions.json", file=sys.stderr)
    sys.exit(1)
print("definitions.json covers every gitops queue, exchange and binding")
PY
