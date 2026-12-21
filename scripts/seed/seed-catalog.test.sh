#!/usr/bin/env bash
# Offline test for seed-catalog.sh: the opt-out exits 0 without touching RabbitMQ, and an
# unreachable management API fails fast with a clear message.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

out="$(SEED_CATALOG=false MGMT_URL=http://127.0.0.1:1 "$here/seed-catalog.sh")"
grep -q "skipping" <<<"$out" || { echo "FAIL: opt-out did not skip" >&2; exit 1; }

if err="$(SEED_TIMEOUT=2 MGMT_URL=http://127.0.0.1:1 "$here/seed-catalog.sh" 2>&1)"; then
  echo "FAIL: expected failure with unreachable RabbitMQ" >&2; exit 1
fi
grep -q "management API not reachable" <<<"$err" || { echo "FAIL: wrong error: $err" >&2; exit 1; }
echo "seed-catalog.test.sh: ok"
