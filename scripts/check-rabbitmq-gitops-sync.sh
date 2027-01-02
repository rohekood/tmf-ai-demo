#!/usr/bin/env bash
# Compare the RabbitMQ topology in tmf-gitops (Queue/Exchange/Binding objects under
# clusters/dev/release/rabbitmq) with scripts/rabbitmq/definitions.json, the topology the
# compose broker is provisioned with. Every gitops object must exist in definitions.json with
# the same durability and arguments (queues, exchanges) or the same source, destination and
# routing key (bindings). The vhost differs on purpose (gitops "tmf", compose "/") and is
# ignored. definitions.json may hold more than gitops (services not yet deployed).
#
# Reverse pass: for every service gitops deploys (a rabbitmq/<service>/ folder), definitions.json
# objects that service's queues need must also be in gitops: the dead-letter chain of each of its
# queues (the x-dead-letter-exchange in definitions.json, the queues bound to that exchange, and
# those bindings) and every binding that targets one of its queues. Anything else in
# definitions.json (services without a gitops folder) is not reported.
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
have_q, have_e, have_b = {}, {}, set()  # have_q / have_e: queue / exchange name -> owning service folder
for path in sorted(glob.glob(os.path.join(dir_, "*", "*.yaml"))):
    for doc in yaml.safe_load_all(open(path)):
        if not doc or doc.get("kind") not in ("Queue", "Exchange", "Binding"):
            continue
        s, rel = doc["spec"], os.path.relpath(path, dir_)
        kind = doc["kind"]
        svc = rel.split(os.sep)[0]
        if kind == "Queue":
            have_q[s["name"]] = svc
        elif kind == "Exchange":
            have_e[s["name"]] = svc
        else:
            have_b.add((s["source"], s["destination"], s["destinationType"], s.get("routingKey", "")))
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
forward = len(problems)

# Reverse pass: definitions.json objects gitops should have for the services it deploys.
def_bindings = defs["bindings"]
reverse = []
def need(svc, present, label):
    if not present:
        reverse.append(f"{svc}: {label} is in definitions.json but missing from gitops")
for qname, svc in sorted(have_q.items()):
    q = queues.get(qname)
    if q is None:
        continue  # reported by the forward pass
    dlx = (q.get("arguments") or {}).get("x-dead-letter-exchange")
    if dlx:
        need(svc, dlx in have_e or dlx not in exchanges, f"dead-letter exchange {dlx} (of queue {qname})")
        for b in def_bindings:
            if b["source"] == dlx and b["destination_type"] == "queue":
                dq = b["destination"]
                need(svc, dq in have_q or dq not in queues, f"dead-letter queue {dq} (of queue {qname})")
                key = (dlx, dq, "queue", b.get("routing_key", ""))
                need(svc, key in have_b, f"binding {dlx} -> {dq} ({key[3]!r})")
    for b in def_bindings:
        if b["destination"] == qname and b["destination_type"] == "queue":
            key = (b["source"], qname, "queue", b.get("routing_key", ""))
            if b["source"] != dlx:
                need(svc, key in have_b, f"binding {key[0]} -> {qname} ({key[3]!r})")

# Exchange-to-exchange bindings (destination_type exchange): needed by the service that declares
# the source exchange, or failing that the destination exchange, in gitops.
for b in def_bindings:
    if b["destination_type"] != "exchange":
        continue
    svc = have_e.get(b["source"]) or have_e.get(b["destination"])
    if svc is None:
        continue  # neither exchange is deployed through gitops
    key = (b["source"], b["destination"], "exchange", b.get("routing_key", ""))
    need(svc, key in have_b, f"binding {key[0]} -> {key[1]} ({key[3]!r})")

for p in problems:
    print(p)
for p in sorted(set(reverse)):
    print("reverse: " + p)
reverse = sorted(set(reverse))
if problems or reverse:
    print(f"{forward} gitops object(s) not matched by definitions.json; "
          f"{len(reverse)} definitions.json object(s) missing from gitops for deployed services", file=sys.stderr)
    sys.exit(1)
print("definitions.json and gitops cover each other for every deployed service")
PY
