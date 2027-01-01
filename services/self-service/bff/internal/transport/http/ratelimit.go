package http

import (
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/time/rate"

	"tmf/pkg/rabbitmq"
	"tmf/services/self-service/bff/internal/ratelimit"
)

// Limiter scopes, used in the rejection log and counters.
const (
	scopeUser      = "user"       // authenticated /api caller, keyed by token sub
	scopePreAuth   = "preauth"    // every /api request before authentication, keyed by client address
	scopeIP        = "ip"         // /api caller without an identity, keyed by client address
	scopeWSIP      = "ws-ip"      // websocket connect, keyed by client address
	scopeWSUser    = "ws-user"    // websocket connect, keyed by token sub
	scopeWSMessage = "ws-message" // data frames on one websocket connection
)

// allScopes lists every scope, in the order /metrics prints them.
var allScopes = []string{scopePreAuth, scopeUser, scopeIP, scopeWSIP, scopeWSUser, scopeWSMessage}

// codeRateLimited is the error code of the 429 response body.
const codeRateLimited = "RATE_LIMITED"

// logEvery throttles the rejection log: the first rejection of a scope is
// logged, then every logEvery-th, so a flood cannot flood the log as well.
const logEvery = 100

// RateLimiter enforces the BFF's request limits (see package ratelimit and
// services/self-service/docs/BFF_RATE_LIMITING.md). A nil *RateLimiter limits
// nothing, which is how RATE_LIMIT_ENABLED=false is wired.
type RateLimiter struct {
	cfg     ratelimit.Config
	user    *ratelimit.Store
	preAuth *ratelimit.Store
	ip      *ratelimit.Store
	wsIP    *ratelimit.Store
	wsUser  *ratelimit.Store

	rejected map[string]*atomic.Uint64
}

// NewRateLimiter builds the limiter for cfg, or returns nil when it is disabled.
func NewRateLimiter(cfg ratelimit.Config) *RateLimiter {
	if !cfg.Enabled {
		return nil
	}
	return newRateLimiter(cfg, time.Now)
}

func newRateLimiter(cfg ratelimit.Config, now func() time.Time) *RateLimiter {
	rl := &RateLimiter{
		cfg:      cfg,
		user:     ratelimit.NewStore(cfg.User, cfg.MaxKeys, now),
		preAuth:  ratelimit.NewStore(cfg.PreAuth, cfg.MaxKeys, now),
		ip:       ratelimit.NewStore(cfg.IP, cfg.MaxKeys, now),
		wsIP:     ratelimit.NewStore(cfg.WSConnect, cfg.MaxKeys, now),
		wsUser:   ratelimit.NewStore(cfg.WSConnect, cfg.MaxKeys, now),
		rejected: map[string]*atomic.Uint64{},
	}
	for _, s := range allScopes {
		rl.rejected[s] = new(atomic.Uint64)
	}
	return rl
}

// Rejected is how many requests the scope has rejected since start.
func (rl *RateLimiter) Rejected(scope string) uint64 {
	if rl == nil {
		return 0
	}
	return rl.rejected[scope].Load()
}

// PreAuth is the coarse per-address ceiling on /api, placed before the auth
// middleware so requests that fail authentication are counted too. The ceiling is
// high (a person never reaches it) and its bucket is separate from the per-user and
// anonymous ones. CORS preflight (OPTIONS) is not counted. Only wrap /api with it:
// the probes, /metrics and the websocket routes are elsewhere.
func (rl *RateLimiter) PreAuth(next http.Handler) http.Handler {
	if rl == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodOptions {
			key := ratelimit.ClientKey(r, rl.cfg.TrustedProxies)
			if ok, retry := rl.preAuth.Allow(key); !ok {
				rl.reject(w, r, scopePreAuth, key, retry)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// API limits an /api request: per user when the request carries a validated
// identity (so it must run after the auth middleware), per client address when
// it does not (the public qualification routes). Place it inside the auth
// middleware and only around /api; the probes and the websocket routes are
// elsewhere and so are never limited by it.
func (rl *RateLimiter) API(next http.Handler) http.Handler {
	if rl == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		store, scope, key := rl.ip, scopeIP, ratelimit.ClientKey(r, rl.cfg.TrustedProxies)
		if sub, _ := r.Context().Value(rabbitmq.ContextKeyUser).(string); sub != "" {
			store, scope, key = rl.user, scopeUser, sub
		}
		if ok, retry := store.Allow(key); !ok {
			rl.reject(w, r, scope, key, retry)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// WSConnect limits websocket upgrades per client address. It runs before the
// handler authenticates, so a flood of connects is cut before any token is
// validated.
func (rl *RateLimiter) WSConnect(next http.Handler) http.Handler {
	if rl == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := ratelimit.ClientKey(r, rl.cfg.TrustedProxies)
		if ok, retry := rl.wsIP.Allow(key); !ok {
			rl.reject(w, r, scopeWSIP, key, retry)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// allowUserConnect takes a connect token for an authenticated websocket user,
// answering 429 itself when there is none.
func (rl *RateLimiter) allowUserConnect(w http.ResponseWriter, r *http.Request, sub string) bool {
	if rl == nil {
		return true
	}
	ok, retry := rl.wsUser.Allow(sub)
	if !ok {
		rl.reject(w, r, scopeWSUser, sub, retry)
	}
	return ok
}

// messageLimiter returns a fresh bucket for one connection's data frames, or
// nil (unlimited) when limiting is off.
func (rl *RateLimiter) messageLimiter() *rate.Limiter {
	if rl == nil {
		return nil
	}
	return ratelimit.NewLimiter(rl.cfg.WSMessage)
}

// closeIfOverMessageLimit reports whether the frame just read exceeds the
// connection's message limit; it then closes the connection with a policy
// violation. lim is nil when unlimited.
func (rl *RateLimiter) closeIfOverMessageLimit(conn *websocket.Conn, lim *rate.Limiter) bool {
	if lim == nil || lim.Allow() {
		return false
	}
	rl.count(scopeWSMessage, "", conn.RemoteAddr().String())
	_ = conn.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "rate limit exceeded"),
		time.Now().Add(time.Second))
	return true
}

// reject answers 429 with a Retry-After of whole seconds (at least 1).
func (rl *RateLimiter) reject(w http.ResponseWriter, r *http.Request, scope, key string, retry time.Duration) {
	secs := max(int(math.Ceil(retry.Seconds())), 1)
	rl.count(scope, key, r.URL.Path)
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	writeJSON(w, http.StatusTooManyRequests, map[string]any{
		"code":              codeRateLimited,
		"message":           "Too many requests, retry later",
		"retryAfterSeconds": secs,
	})
}

func (rl *RateLimiter) count(scope, key, where string) {
	n := rl.rejected[scope].Add(1)
	if n == 1 || n%logEvery == 0 {
		slog.Warn("request rate limited", "scope", scope, "key", key, "where", where, "rejected_total", n)
	}
}
