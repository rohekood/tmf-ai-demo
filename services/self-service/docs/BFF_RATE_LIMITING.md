# BFF rate limiting

The BFF limits how fast one caller may use its API and websockets, so a runaway script, a
stuck retry loop or a flood cannot starve the other customers or the backends behind it. A rejected
request gets `429 Too Many Requests` with a `Retry-After` header.

Code: `bff/internal/ratelimit` (token-bucket store, client address resolution, configuration) and
`bff/internal/transport/http/ratelimit.go` (the HTTP and websocket enforcement). The buckets are
`golang.org/x/time/rate` (BSD-3-Clause, the Go project's own module).

## What is limited

| Scope | Applies to | Key | Default (rate, burst) |
|:------|:-----------|:----|:----------------------|
| `user` | `/api/*` with a valid token | the token's `sub` | 20 req/s, 60 |
| `preauth` | every `/api/*` request, counted before the token is checked (so failed authentication is bounded too) | client address | 100 req/s, 300 |
| `ip` | `/api/*` without an identity: the public qualification routes (`POST /api/qualification/check`, `GET /api/qualification/session/{id}`) | client address | 5 req/s, 20 |
| `ws-ip` | `/ws/events` and `/ws/debug` connects, before the token is checked | client address | 0.5 conn/s, 10 |
| `ws-user` | `/ws/events` connects, after the token is checked | the token's `sub` | 0.5 conn/s, 10 |
| `ws-message` | data frames a connected websocket client sends (the server needs none; pings, pongs and close frames do not count) | the connection | 10 msg/s, 20 |

- An authenticated caller is counted per user, not per address: two users behind one office NAT do
  not share a bucket, and a user who changes address keeps one.
- A request whose token is missing or invalid is answered `401` by the auth middleware, before the
  per-user and per-address limiters see it. The `preauth` scope runs before the auth middleware, so
  those 401s count against the caller's address: past the ceiling the caller gets `429` instead of
  an unbounded stream of signature checks. The ceiling is deliberately high and its bucket separate
  from the others, so a person (or a large NAT of people) never meets it; it is a flood guard, not a
  usage policy. CORS preflight (`OPTIONS`) is not counted.
- Not limited: `/healthz`, `/readyz` (outside `/api`, so kubelet probes can never be refused) and
  CORS preflight (`OPTIONS`, answered before the limiter).
- Over the burst on a websocket connection, the server closes it with close code 1008 (policy
  violation, reason `rate limit exceeded`); the UI hooks reconnect with backoff.

## The 429 response

```
HTTP/1.1 429 Too Many Requests
Retry-After: 3
Content-Type: application/json

{"code":"RATE_LIMITED","message":"Too many requests, retry later","retryAfterSeconds":3}
```

`Retry-After` is the number of whole seconds (at least 1, rounded up) until the caller's bucket has
a token again. A rejected request does not consume a future token, so waiting `Retry-After` always
works. The websocket connect handshake gets the same response (no upgrade).

The shop (`ui/src/api/client.ts`) honours it: on a 429 whose `Retry-After` is at most 5 s it waits
that long and repeats the request once; a longer wait or a second 429 reaches the page as the usual
request error, which the pages already show. Which methods are repeated depends on who sent the 429:
GET and HEAD are always repeated, because repeating a read is harmless. POST, PUT, PATCH and DELETE
are repeated only when the response body has `code: "RATE_LIMITED"`, which only the BFF limiter sends,
before the request is processed. A 429 without that code may have been relayed by a proxy or an
upstream that already acted on the request, so the shop does not repeat it (it could do the work
twice) and the page shows the error.

## Configuration

All variables are optional; an unset or empty one means the default. They are validated when the
BFF starts: a malformed value stops the BFF with an error naming the variable.

| Variable | Default | Meaning |
|:---------|:--------|:--------|
| `RATE_LIMIT_ENABLED` | `true` | `false` turns every limit off |
| `RATE_LIMIT_USER_RPS` / `_BURST` | 20 / 60 | `user` scope; rate is a positive number, burst an integer >= 1 |
| `RATE_LIMIT_IP_RPS` / `_BURST` | 5 / 20 | `ip` scope |
| `RATE_LIMIT_PREAUTH_RPS` / `_BURST` | 100 / 300 | `preauth` scope |
| `RATE_LIMIT_WS_CONNECT_RPS` / `_BURST` | 0.5 / 10 | `ws-ip` and `ws-user` scopes (one bucket each) |
| `RATE_LIMIT_WS_MESSAGE_RPS` / `_BURST` | 10 / 20 | `ws-message` scope |
| `RATE_LIMIT_MAX_KEYS` | 50000 | most buckets each store keeps |
| `RATE_LIMIT_TRUSTED_PROXIES` | empty | comma separated IPs or CIDRs whose `X-Forwarded-For` is believed |

The Helm chart exposes them as `env.rateLimit.*` (`releases/charts/bff/values.yaml`), docker compose
as the same variable names. The `RATE_LIMIT_PREAUTH_*` variables are not wired into either yet (the
binary default applies): see the follow-up `real-bff-rate-limiting-chart-followups`.

The defaults suit a person using the shop (a page makes a handful of calls; the 60-call burst
covers a page load) and stop a script within seconds. Tune per environment from the rejection log.

## Client address behind the proxies

The BFF is reached through the self-service nginx, which sits behind the ingress controller. The TCP
peer the BFF sees is therefore always a proxy, and the client's address is only in
`X-Forwarded-For`, a header any client can write. The BFF uses it only through
`RATE_LIMIT_TRUSTED_PROXIES`:

1. If the TCP peer is not a trusted proxy, the peer is the client and the header is ignored (a
   caller reaching the BFF directly cannot buy a fresh bucket by rotating the header).
2. If it is, the header is read from the right: every address that is itself a trusted proxy is
   skipped and the first one that is not is the client. Entries a client prepended further left are
   never reached. A malformed entry ends the walk at the last valid address. Multiple header lines
   count as one list.

With no trusted proxy configured (the default in the binary, and the narrowest one: nobody's header
is believed), every request is keyed by the peer. Behind nginx that would put all anonymous callers
in one `ip` bucket, so the chart and compose currently default to the private ranges; narrowing that
default to the pod and ingress CIDRs, and turning `networkPolicy` on by default, are chart and
compose changes tracked in `real-bff-rate-limiting-chart-followups`. Until then, narrow it per
environment where you know the CIDRs. A range
an outsider can connect from must never be listed: that hands them the header.

**In-cluster spoofing.** The private-range default means any pod that can reach the BFF (or nginx)
is a trusted proxy, so it can write `X-Forwarded-For` and pick any client address. That pod can
evade the anonymous per-IP bucket and the websocket-connect bucket by rotating the address. Per-user
limits are unaffected: they are keyed by the authenticated subject, not the address. To narrow
this, set `RATE_LIMIT_TRUSTED_PROXIES` to the ingress and pod CIDRs actually in use, and enable
`networkPolicy` in the chart so only the ingress can reach the BFF.

IPv6 clients are keyed by their `/64`, since one subscriber holds the whole prefix and could
otherwise open 2^64 buckets.

## Several replicas

The state is in memory and per replica; there is no shared store. Decision and effect:

- A Service spreads a caller's requests over the replicas, so the effective ceiling for one caller
  across the cluster is the configured limit times the number of replicas that serve them (at most
  `replicaCount`, or the HPA's current size), and the burst likewise. Choose values with that in
  mind: for a cluster ceiling of R req/s over N replicas, set `RATE_LIMIT_*_RPS` to about R/N. The
  limits are an abuse guard, not a billing meter, so this imprecision is acceptable.
- A shared store (Redis exists in the stack, but outside the cluster and not used by the BFF) would
  make the limit exact at the price of a network round trip on every request and a new way for the
  BFF to fail: when the store is down the BFF must either refuse everybody (fail closed) or lose its
  protection (fail open). The in-memory limiter has neither problem, adds no latency and no
  dependency, and a replica that restarts only forgets its buckets (a caller gets a fresh burst).
  Revisit it if exact cluster-wide limits are ever a requirement (an API product with quotas, for
  example); the `Store.Allow(key)` method is the seam to replace.
- The ingress controller could add a coarse per-address limit in front of everything
  (`nginx.ingress.kubernetes.io/limit-rps`); it would be complementary and independent of these.
  No ingress limiter is configured in any chart or compose file; the BFF's own `preauth` scope now
  covers the failed-authentication case, so the annotation is optional defence in depth.

## Memory

Each store holds one small token bucket per live key and is bounded in two ways: a bucket idle for
longer than it takes to refill completely (at least one minute, at most 24 hours) is dropped, which
changes nothing for the caller since a refilled bucket equals a new one; and when
`RATE_LIMIT_MAX_KEYS` buckets are live the least recently used one is evicted. Eviction under a
flood of distinct keys gives an evicted key a fresh burst, which is the price of a hard memory
bound (a few hundred bytes per bucket: roughly 10 to 20 MB per store at the default 50000 keys). Expiry is done while serving a request;
there is no background goroutine.

## Observability

A rejection is logged at `warn` (`request rate limited`, with `scope`, `key`, `where` and
`rejected_total`). To keep a flood from becoming a log flood, the first rejection of each scope is
logged, then every 100th.

`GET /metrics` on the BFF port serves the counters in the Prometheus text format:

```
bff_rate_limit_enabled 1
bff_rate_limit_rejected_total{scope="preauth"} 0
bff_rate_limit_rejected_total{scope="user"} 0
... ip, ws-ip, ws-user, ws-message
```

The only label is the bounded `scope`. The route must stay free of per-user or per-address labels
(unbounded cardinality, and personal data); a test (`TestMetricsRoute`) fails if one appears.

Every scope is always printed (zero until it rejects) so a rate query has a series from the start;
the counters reset when the pod restarts (`rate()` handles that). With limiting off, `enabled` is 0
and the counters stay 0. The route is outside `/api`: not authenticated and not limited. The
self-service nginx proxies only `/api/` and `/ws/`, so it is not reachable through the ingress; it
is for an in-cluster scraper, and `networkPolicy` should allow only that scraper. Scrape
configuration and an alert on a sustained `rate(bff_rate_limit_rejected_total[5m]) > 0` are chart
work, tracked in `real-bff-rate-limiting-chart-followups`.

## Known limitations

- **Per replica, not cluster-wide.** See Several replicas: the cluster ceiling is the limit times
  the replica count, and a restart resets the replica's buckets.
- **Failed authentication is bounded, not blocked.** The `preauth` scope allows a sustained 100
  requests/s per address (burst 300) through the auth middleware, whatever the result. Behind the
  in-cluster spoofing caveat above it is keyed by a header a pod can write, like the other
  per-address scopes.
- **`/ws/debug` has no per-user connect limit.** It is a developer feed that is already behind the
  per-address connect limit and a token; only `/ws/events` has the per-user connect limit.
- **Shared addresses.** A large NAT shares one `ip` bucket for its anonymous callers (qualification
  only; signed-in users are per user). Raise `RATE_LIMIT_IP_*` if a known site needs it.
- **Shared `preauth` bucket.** `preauth` (100 req/s, burst 300) counts every `/api` request per
  client address, signed in or not. Where the BFF sees one shared address, one noisy client can lock
  everyone behind it out of `/api` with 429: an office or site NAT, or, when
  `RATE_LIMIT_TRUSTED_PROXIES` does not match the fronting nginx/ingress, every user collapsed onto
  the proxy pod's address. Make sure the trusted proxies match the fronting proxy: the BFF logs the
  configured ranges at startup (`rate limiting: trusted proxies ...`) and warns when the list is
  empty while limiting is on. Raise `RATE_LIMIT_PREAUTH_*` for a known shared site.
- **Eviction resets a bucket**, so a flood of more than `RATE_LIMIT_MAX_KEYS` distinct keys can give
  each of them a fresh burst. The memory bound is the point of that trade.
