#!/usr/bin/env bash
# Offline test for review-held-order.sh: REVIEW_PUBLISH points at a shim that records the publish
# request, so validation, the command and the management API request are checked without a broker.
set -euo pipefail
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
script="$here/review-held-order.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

cat >"$work/publish" <<'SHIM'
#!/usr/bin/env bash
cat >"$STUB_DIR/request"
echo "${STUB_ANSWER:-{\"routed\":true\}}"
SHIM
chmod +x "$work/publish"
export STUB_DIR="$work" REVIEW_PUBLISH="$work/publish"
order=0c1d2e3f-6a53-4c8e-9f55-0e0b3a8e7a22

out="$("$script" "$order" approve)"
[ "$(jq -r .routing_key "$work/request")" = "cmd.order.management.review" ] || fail "routing key: $(cat "$work/request")"
[ "$(jq -r .payload_encoding "$work/request")" = "string" ] || fail "payload encoding"
[ "$(jq -c '.payload | fromjson' "$work/request")" = "{\"orderId\":\"$order\",\"decision\":\"approved\"}" ] || fail "approve command: $(cat "$work/request")"
case "$out" in *"approved $order"*) ;; *) fail "summary: $out" ;; esac

"$script" "$order" reject --reason 'fraud "suspected"; call back' >/dev/null
[ "$(jq -r '.payload | fromjson | .decision' "$work/request")" = "rejected" ] || fail "reject decision"
[ "$(jq -r '.payload | fromjson | .reason' "$work/request")" = 'fraud "suspected"; call back' ] || fail "the reason must survive as data: $(cat "$work/request")"

# Validation: nothing is published.
rm -f "$work/request"
for bad in "" "nope approve" "$order" "$order maybe" "$order approve --bogus x" "$order approve --reason" "$order approve extra"; do
  # shellcheck disable=SC2086 # the word splitting is the point
  if "$script" $bad >/dev/null 2>&1; then fail "accepted: $bad"; fi
done
[ ! -e "$work/request" ] || fail "published for invalid input"

# A command the broker did not route (or a failed publish) fails the script, with no success line.
if STUB_ANSWER='{"routed":false}' "$script" "$order" approve >"$work/out" 2>&1; then fail "unrouted accepted"; fi
grep -q "did not route" "$work/out" || fail "unrouted message: $(cat "$work/out")"
cat >"$work/publish" <<'SHIM'
#!/usr/bin/env bash
exit 22
SHIM
if "$script" "$order" approve >"$work/out" 2>&1; then fail "publish failure ignored"; fi
grep -q "published" "$work/out" && fail "a success line after a failed publish"

# The default publisher talks to the management API (curl is the only other dependency).
mkdir "$work/bin"
cat >"$work/bin/curl" <<'SHIM'
#!/usr/bin/env bash
printf '%s\n' "$@" >"$STUB_DIR/curl-args"
cat >"$STUB_DIR/curl-body"
echo '{"routed":true}'
SHIM
chmod +x "$work/bin/curl"
PATH="$work/bin:$PATH" REVIEW_PUBLISH="" RABBITMQ_MGMT_URL=http://rabbit:15672 RABBITMQ_USER=op RABBITMQ_PASSWORD=pw "$script" "$order" approve >/dev/null
grep -qx 'http://rabbit:15672/api/exchanges/%2F/ex.domain.order/publish' "$work/curl-args" || fail "url: $(cat "$work/curl-args")"
grep -qx 'op:pw' "$work/curl-args" || fail "credentials"
[ "$(jq -r .routing_key "$work/curl-body")" = "cmd.order.management.review" ] || fail "curl body"
echo "review-held-order.test.sh: ok"
