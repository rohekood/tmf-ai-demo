package http

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"tmf/pkg/rabbitmq"
	"tmf/services/self-service/bff/internal/ratelimit"
)

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func rlConfig() ratelimit.Config {
	return ratelimit.Config{
		Enabled:   true,
		User:      ratelimit.Limit{Rate: 1, Burst: 3},
		PreAuth:   ratelimit.Limit{Rate: 1, Burst: 5},
		IP:        ratelimit.Limit{Rate: 1, Burst: 2},
		WSConnect: ratelimit.Limit{Rate: 1, Burst: 2},
		WSMessage: ratelimit.Limit{Rate: 1, Burst: 2},
		MaxKeys:   100,
	}
}

func newTestLimiter(cfg ratelimit.Config) (*RateLimiter, *testClock) {
	c := &testClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	return newRateLimiter(cfg, c.now), c
}

var okHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })

func do(h http.Handler, remote, sub string, hdr ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, "/api/x", nil)
	r.RemoteAddr = remote
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	if sub != "" {
		r = r.WithContext(context.WithValue(r.Context(), rabbitmq.ContextKeyUser, sub))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestRateLimiter_APIPerUser(t *testing.T) {
	rl, clock := newTestLimiter(rlConfig())
	h := rl.API(okHandler)
	for i := 0; i < 3; i++ {
		if w := do(h, "203.0.113.1:1", "alice"); w.Code != http.StatusNoContent {
			t.Fatalf("request %d: %d", i, w.Code)
		}
	}
	w := do(h, "203.0.113.1:1", "alice")
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("over the limit: %d, want 429", w.Code)
	}
	if got := w.Header().Get("Retry-After"); got != "1" {
		t.Errorf("Retry-After = %q, want 1", got)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	if body := w.Body.String(); !strings.Contains(body, `"code":"RATE_LIMITED"`) || !strings.Contains(body, `"retryAfterSeconds":1`) {
		t.Errorf("body = %s", body)
	}
	// Another user from the SAME address is unaffected: the limit is per user.
	if w := do(h, "203.0.113.1:1", "bob"); w.Code != http.StatusNoContent {
		t.Errorf("bob limited by alice's traffic: %d", w.Code)
	}
	if rl.Rejected(scopeUser) != 1 {
		t.Errorf("rejected(user) = %d", rl.Rejected(scopeUser))
	}
	clock.advance(time.Second)
	if w := do(h, "203.0.113.1:1", "alice"); w.Code != http.StatusNoContent {
		t.Errorf("alice not served after the retry delay: %d", w.Code)
	}
}

func TestRateLimiter_APIAnonymousPerIP(t *testing.T) {
	cfg := rlConfig()
	cfg.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	rl, _ := newTestLimiter(cfg)
	h := rl.API(okHandler)
	via := func(client string) *httptest.ResponseRecorder {
		return do(h, "10.0.0.5:9", "", "X-Forwarded-For", client)
	}
	for i := 0; i < 2; i++ {
		if w := via("198.51.100.1"); w.Code != http.StatusNoContent {
			t.Fatalf("request %d: %d", i, w.Code)
		}
	}
	if w := via("198.51.100.1"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("third anonymous request: %d, want 429", w.Code)
	}
	if w := via("198.51.100.2"); w.Code != http.StatusNoContent {
		t.Fatalf("a different client behind the same proxy was limited: %d", w.Code)
	}
	// A spoofed header from an untrusted peer does not buy a fresh bucket.
	for i := 0; i < 2; i++ {
		do(h, "203.0.113.9:1", "", "X-Forwarded-For", "1.1.1.1")
	}
	if w := do(h, "203.0.113.9:1", "", "X-Forwarded-For", "2.2.2.2"); w.Code != http.StatusTooManyRequests {
		t.Fatalf("rotating X-Forwarded-For evaded the limit: %d", w.Code)
	}
	if rl.Rejected(scopeIP) != 2 {
		t.Errorf("rejected(ip) = %d, want 2", rl.Rejected(scopeIP))
	}
}

func TestRateLimiter_RetryAfterRoundsUpAndIsAtLeastOne(t *testing.T) {
	cfg := rlConfig()
	cfg.IP = ratelimit.Limit{Rate: 0.4, Burst: 1} // 2.5s to the next token
	rl, _ := newTestLimiter(cfg)
	h := rl.API(okHandler)
	do(h, "203.0.113.1:1", "")
	if got := do(h, "203.0.113.1:1", "").Header().Get("Retry-After"); got != "3" {
		t.Errorf("Retry-After = %q, want 3 (2.5s rounded up)", got)
	}
	w := httptest.NewRecorder()
	rl.reject(w, httptest.NewRequest("GET", "/", nil), scopeIP, "k", 0)
	if got := w.Header().Get("Retry-After"); got != "1" {
		t.Errorf("zero delay Retry-After = %q, want 1", got)
	}
}

func TestRateLimiter_NilLimitsNothing(t *testing.T) {
	if rl := NewRateLimiter(ratelimit.Config{Enabled: false}); rl != nil {
		t.Fatal("disabled config produced a limiter")
	}
	var rl *RateLimiter
	for _, h := range []http.Handler{rl.API(okHandler), rl.WSConnect(okHandler)} {
		for i := 0; i < 500; i++ {
			if w := do(h, "203.0.113.1:1", "alice"); w.Code != http.StatusNoContent {
				t.Fatalf("nil limiter rejected request %d", i)
			}
		}
	}
	if rl.Rejected(scopeUser) != 0 {
		t.Error("nil limiter reports rejections")
	}
	if rl.messageLimiter() != nil {
		t.Error("nil limiter has a message limiter")
	}
	if !rl.allowUserConnect(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), "alice") {
		t.Error("nil limiter refused a user connect")
	}
	if real := NewRateLimiter(rlConfig()); real == nil {
		t.Fatal("enabled config produced no limiter")
	}
}

func TestRateLimiter_ProbesAndPreflightAreOutsideTheLimiter(t *testing.T) {
	// The limiter wraps only /api behind auth (cmd/server), and the CORS
	// middleware answers OPTIONS before it; here: health routes registered on
	// the mux are served although the same client is exhausted on /api.
	rl, _ := newTestLimiter(rlConfig())
	mux := http.NewServeMux()
	RegisterHealthRoutes(mux, func() bool { return true })
	mux.Handle("/api/", okHandler)
	apiMux := rl.API(mux)
	root := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api") {
			apiMux.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
	for i := 0; i < 10; i++ {
		do(root, "203.0.113.1:1", "")
	}
	for i := 0; i < 20; i++ {
		r := httptest.NewRequest("GET", "/healthz", nil)
		r.RemoteAddr = "203.0.113.1:1"
		w := httptest.NewRecorder()
		root.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("/healthz limited: %d", w.Code)
		}
	}
}

func TestRateLimiter_RejectionLogIsThrottled(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)

	rl, _ := newTestLimiter(rlConfig())
	h := rl.API(okHandler)
	for i := 0; i < 2+250; i++ { // burst 2, then 250 rejections
		do(h, "203.0.113.1:1", "")
	}
	if got := strings.Count(buf.String(), "request rate limited"); got != 3 { // rejections 1, 100, 200
		t.Fatalf("logged %d times for 250 rejections, want 3:\n%s", got, buf.String())
	}
	if !strings.Contains(buf.String(), "scope=ip") || !strings.Contains(buf.String(), "key=203.0.113.1") {
		t.Errorf("log lacks scope/key: %s", buf.String())
	}
}

func TestRateLimiter_WSConnectPerIP(t *testing.T) {
	rl, _ := newTestLimiter(rlConfig())
	h := rl.WSConnect(okHandler)
	for i := 0; i < 2; i++ {
		if w := do(h, "203.0.113.1:1", ""); w.Code != http.StatusNoContent {
			t.Fatalf("connect %d: %d", i, w.Code)
		}
	}
	w := do(h, "203.0.113.1:1", "")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("third connect: %d retry-after=%q", w.Code, w.Header().Get("Retry-After"))
	}
	if w := do(h, "203.0.113.2:1", ""); w.Code != http.StatusNoContent {
		t.Errorf("other address limited: %d", w.Code)
	}
}

func TestEventsHandler_ConnectPerUserLimit(t *testing.T) {
	rl, _ := newTestLimiter(rlConfig())
	reg := newFakeRegistry()
	s := httptest.NewServer(NewEventsHandler(claimsValidator{}, NewWSUpgrader(nil), reg, WithRateLimiter(rl)))
	defer s.Close()
	var conns []*websocket.Conn
	for i := 0; i < 2; i++ {
		c, _, err := dialWith(t, s, "", "", "tmf.v1", "access_token.alice")
		if err != nil {
			t.Fatalf("connect %d: %v", i, err)
		}
		conns = append(conns, c)
	}
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	_, resp, err := dialWith(t, s, "", "", "tmf.v1", "access_token.alice")
	if err == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("third connect: %v %v, want 429 with Retry-After", resp, err)
	}
	// another user is not affected, and an invalid token still gets 401, not 429
	c, _, err := dialWith(t, s, "", "", "tmf.v1", "access_token.bob")
	if err != nil {
		t.Fatalf("bob: %v", err)
	}
	conns = append(conns, c)
	if _, resp, err = dialWith(t, s, "", "", "tmf.v1", "access_token.bad"); err == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token: %v %v", resp, err)
	}
}

func expectPolicyClose(t *testing.T, c *websocket.Conn) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _, err := c.ReadMessage()
	if !websocket.IsCloseError(err, websocket.ClosePolicyViolation) {
		t.Fatalf("read error = %v, want a policy violation close", err)
	}
}

func TestEventsHandler_MessageLimitClosesConnection(t *testing.T) {
	cfg := rlConfig()
	cfg.WSMessage = ratelimit.Limit{Rate: 0.01, Burst: 2}
	rl, _ := newTestLimiter(cfg)
	s := httptest.NewServer(NewEventsHandler(claimsValidator{}, NewWSUpgrader(nil), newFakeRegistry(), WithRateLimiter(rl)))
	defer s.Close()
	c, _, err := dialWith(t, s, "", "", "tmf.v1", "access_token.alice")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	for i := 0; i < 3; i++ {
		if err := c.WriteMessage(websocket.TextMessage, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	expectPolicyClose(t, c)
	if rl.Rejected(scopeWSMessage) != 1 {
		t.Errorf("rejected(ws-message) = %d", rl.Rejected(scopeWSMessage))
	}
}

func TestEventsHandler_ControlFramesAreNotMessages(t *testing.T) {
	cfg := rlConfig()
	cfg.WSMessage = ratelimit.Limit{Rate: 0.01, Burst: 1}
	rl, _ := newTestLimiter(cfg)
	s := httptest.NewServer(NewEventsHandler(claimsValidator{}, NewWSUpgrader(nil), newFakeRegistry(), WithRateLimiter(rl)))
	defer s.Close()
	c, _, err := dialWith(t, s, "", "", "tmf.v1", "access_token.alice")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	pong := make(chan struct{}, 20)
	c.SetPongHandler(func(string) error { pong <- struct{}{}; return nil })
	go func() { // drive the client's read loop so pongs are delivered
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}()
	for i := 0; i < 10; i++ {
		if err := c.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second)); err != nil {
			t.Fatalf("ping %d: %v", i, err)
		}
	}
	for i := 0; i < 10; i++ {
		select {
		case <-pong:
		case <-time.After(3 * time.Second):
			t.Fatalf("pong %d never arrived: pings were limited", i)
		}
	}
	if rl.Rejected(scopeWSMessage) != 0 {
		t.Error("control frames counted as messages")
	}
}

func TestHub_ServeWs_MessageLimitClosesConnection(t *testing.T) {
	cfg := rlConfig()
	cfg.WSMessage = ratelimit.Limit{Rate: 0.01, Burst: 1}
	rl, _ := newTestLimiter(cfg)
	hub := newRunningHub(t)
	hub.SetTokenValidator(&stubValidator{})
	hub.SetRateLimiter(rl)
	s := httptest.NewServer(http.HandlerFunc(hub.ServeWs))
	defer s.Close()
	c, _, err := websocket.DefaultDialer.Dial(wsURL(s), http.Header{"Sec-Websocket-Protocol": {"tmf.v1, access_token.good"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	for i := 0; i < 2; i++ {
		if err := c.WriteMessage(websocket.TextMessage, []byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	expectPolicyClose(t, c)
}

func TestRateLimiter_PreAuthCountsEveryRequestPerAddress(t *testing.T) {
	rl, clock := newTestLimiter(rlConfig())
	// The inner handler stands in for auth: it refuses every request with 401.
	h := rl.PreAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	for i := 0; i < 5; i++ {
		if w := do(h, "203.0.113.1:1", ""); w.Code != http.StatusUnauthorized {
			t.Fatalf("request %d: %d, want 401", i, w.Code)
		}
	}
	w := do(h, "203.0.113.1:1", "")
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") != "1" {
		t.Fatalf("failed auth over the ceiling: %d retry-after=%q, want 429/1", w.Code, w.Header().Get("Retry-After"))
	}
	if got := rl.Rejected(scopePreAuth); got != 1 {
		t.Errorf("preauth rejected = %d, want 1", got)
	}
	if w := do(h, "203.0.113.2:1", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("another address: %d, want 401", w.Code)
	}
	// Preflight is never counted, even from the exhausted address.
	r := httptest.NewRequest(http.MethodOptions, "/api/x", nil)
	r.RemoteAddr = "203.0.113.1:1"
	pw := httptest.NewRecorder()
	h.ServeHTTP(pw, r)
	if pw.Code != http.StatusUnauthorized {
		t.Errorf("OPTIONS: %d, want passed through", pw.Code)
	}
	clock.advance(time.Second)
	if w := do(h, "203.0.113.1:1", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("after refill: %d, want 401", w.Code)
	}
	// The preauth bucket is separate from the per-user one.
	if w := do(rl.API(okHandler), "203.0.113.1:1", "alice"); w.Code != http.StatusNoContent {
		t.Errorf("user bucket affected by preauth: %d", w.Code)
	}
}

func TestRateLimiter_PreAuthNilLimitsNothing(t *testing.T) {
	var rl *RateLimiter
	if w := do(rl.PreAuth(okHandler), "203.0.113.1:1", ""); w.Code != http.StatusNoContent {
		t.Fatalf("nil PreAuth: %d", w.Code)
	}
}

func TestMetricsRoute(t *testing.T) {
	scrape := func(rl *RateLimiter) (int, string, string) {
		mux := http.NewServeMux()
		RegisterMetricsRoute(mux, rl)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		return w.Code, w.Header().Get("Content-Type"), w.Body.String()
	}
	rl, _ := newTestLimiter(rlConfig())
	h := rl.API(okHandler)
	for i := 0; i < 5; i++ { // burst 3, so 2 rejected
		do(h, "203.0.113.1:1", "alice")
	}
	code, ct, body := scrape(rl)
	if code != http.StatusOK || !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Fatalf("code=%d content-type=%q", code, ct)
	}
	for _, want := range []string{
		"bff_rate_limit_enabled 1\n",
		`bff_rate_limit_rejected_total{scope="user"} 2` + "\n",
		`bff_rate_limit_rejected_total{scope="preauth"} 0` + "\n",
		`bff_rate_limit_rejected_total{scope="ws-message"} 0` + "\n",
		"# TYPE bff_rate_limit_rejected_total counter\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics missing %q in:\n%s", want, body)
		}
	}
	// The route must stay free of per-user or per-address labels: the only label
	// is the bounded scope, so a caller cannot grow the series set.
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "#") || !strings.Contains(line, "{") {
			continue
		}
		if !strings.HasPrefix(line, "bff_rate_limit_rejected_total{scope=") || strings.Count(line, "=") != 1 ||
			strings.Contains(line, "alice") || strings.Contains(line, "203.0.113.1") {
			t.Errorf("unexpected labelled series %q", line)
		}
	}
	// Limiting off: still served, all zero.
	_, _, off := scrape(nil)
	if !strings.Contains(off, "bff_rate_limit_enabled 0\n") || !strings.Contains(off, `{scope="user"} 0`) {
		t.Errorf("disabled metrics:\n%s", off)
	}
	// Only GET.
	mux := http.NewServeMux()
	RegisterMetricsRoute(mux, rl)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /metrics: %d", w.Code)
	}
}
