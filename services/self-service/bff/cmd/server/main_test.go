package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/auth0/go-jwt-middleware/v2/validator"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"

	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"tmf/pkg/rabbitmq"
	"tmf/services/self-service/bff/internal/auth"
	"tmf/services/self-service/bff/internal/config"
	bffrmq "tmf/services/self-service/bff/internal/transport/rabbitmq"
)

type mockTokenValidator struct{}

func (m *mockTokenValidator) ValidateToken(ctx context.Context, tokenString string) (any, error) {
	if tokenString == "bad" {
		return nil, errors.New("invalid token")
	}
	return &validator.ValidatedClaims{RegisteredClaims: validator.RegisteredClaims{Subject: "user-" + tokenString}}, nil
}

type mockConsumer struct{}

func (m *mockConsumer) Subscribe(topic string, handler rabbitmq.ConsumerHandler) error {
	return nil
}
func (m *mockConsumer) Close() error {
	return nil
}

// stubDeps replaces every injectable dependency of run() with a harmless fake
// and restores the originals when the test ends.
func stubDeps(t *testing.T) {
	t.Helper()
	oc, ocons, ov, od, ol, osd, of, odl := newClientFunc, newConsumerFunc, newAuthValidatorFunc, startDebugConsumerFunc, listenAndServeFunc, shutdownFunc, fatalf, debugLostFunc
	t.Cleanup(func() {
		newClientFunc, newConsumerFunc, newAuthValidatorFunc = oc, ocons, ov
		startDebugConsumerFunc, listenAndServeFunc, shutdownFunc, fatalf, debugLostFunc = od, ol, osd, of, odl
	})
	t.Setenv("PORT", "0") // use random port
	t.Setenv("AUTH_ISSUER_MODE", "")
	newClientFunc = func(url string) (*bffrmq.Client, error) {
		// A client with a nil RPCClient: it would panic if used, but run() does not use it.
		return &bffrmq.Client{}, nil
	}
	newConsumerFunc = func(url, exchange, queue string, _ ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, <-chan *amqp.Error, error) {
		return &mockConsumer{}, make(chan *amqp.Error), nil
	}
	newAuthValidatorFunc = func(_ *config.Config) (auth.TokenValidator, error) {
		return &mockTokenValidator{}, nil
	}
	startDebugConsumerFunc = func(dc *bffrmq.DebugConsumer, exchange string) error { return nil }
	shutdownFunc = func(srv *http.Server, ctx context.Context) error { return nil }
}

func interruptSelf(t *testing.T) {
	t.Helper()
	p, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatalf("find process: %v", err)
	}
	if err := p.Signal(os.Interrupt); err != nil {
		t.Fatalf("signal interrupt: %v", err)
	}
}

func TestRun_Success(t *testing.T) {
	stubDeps(t)
	listenAndServeCalled := make(chan bool)
	listenAndServeFunc = func(srv *http.Server) error {
		listenAndServeCalled <- true
		return http.ErrServerClosed
	}
	startDebugConsumerFunc = func(dc *bffrmq.DebugConsumer, exchange string) error {
		return errors.New("debug subscriber down") // only logged
	}

	done := make(chan error, 1)
	go func() { done <- run() }()

	select {
	case <-listenAndServeCalled:
	case <-time.After(2 * time.Second):
		t.Fatal("Timeout waiting for ListenAndServe")
	}
	interruptSelf(t)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run() = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Timeout waiting for run to return")
	}
}

func TestRun_ServesAuthRouting(t *testing.T) {
	stubDeps(t)
	var handler http.Handler
	listenAndServeCalled := make(chan bool)
	listenAndServeFunc = func(srv *http.Server) error {
		handler = srv.Handler
		listenAndServeCalled <- true
		return http.ErrServerClosed
	}
	done := make(chan error, 1)
	go func() { done <- run() }()
	<-listenAndServeCalled

	// The mock validator rejects every token (nil claims), so a protected API
	// route must answer 401 while a non-API route and a public route pass auth.
	for path, wantNot401 := range map[string]bool{"/api/customers": false, "/healthz-nope": true} {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		handler.ServeHTTP(rr, req)
		if (rr.Code != http.StatusUnauthorized) != wantNot401 {
			t.Errorf("%s: status %d", path, rr.Code)
		}
	}
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/qualification/session/abc", nil))
	if rr.Code == http.StatusUnauthorized {
		t.Errorf("public route must not require auth, got %d", rr.Code)
	}
	interruptSelf(t)
	if err := <-done; err != nil {
		t.Errorf("run() = %v", err)
	}
}

func TestRun_FailurePaths(t *testing.T) {
	boom := errors.New("boom")
	cases := []struct {
		name string
		prep func()
		want string
	}{
		{"invalid config", func() { t.Setenv("AUTH_ISSUER_MODE", "bogus") }, "invalid configuration"},
		{"rabbitmq", func() { newClientFunc = func(string) (*bffrmq.Client, error) { return nil, boom } }, "failed to connect to RabbitMQ"},
		{"validator", func() {
			newAuthValidatorFunc = func(*config.Config) (auth.TokenValidator, error) { return nil, boom }
		}, "failed to initialize auth validator"},
		{"consumer", func() {
			newConsumerFunc = func(string, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, <-chan *amqp.Error, error) {
				return nil, nil, boom
			}
		}, "failed to create event consumer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stubDeps(t)
			tc.prep()
			err := run()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("run() = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRun_ShutdownError(t *testing.T) {
	stubDeps(t)
	shutdownFunc = func(*http.Server, context.Context) error { return errors.New("stuck") }
	listenAndServeCalled := make(chan bool)
	listenAndServeFunc = func(*http.Server) error {
		listenAndServeCalled <- true
		return http.ErrServerClosed
	}
	done := make(chan error, 1)
	go func() { done <- run() }()
	<-listenAndServeCalled
	interruptSelf(t)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "forced to shutdown") {
		t.Fatalf("run() = %v", err)
	}
}

func TestRun_ListenError(t *testing.T) {
	stubDeps(t)
	fatal := make(chan string, 1)
	fatalf = func(format string, args ...any) { fatal <- fmt.Sprintf(format, args...) }
	listenAndServeFunc = func(*http.Server) error { return errors.New("address in use") }
	done := make(chan error, 1)
	go func() { done <- run() }()
	select {
	case msg := <-fatal:
		if !strings.Contains(msg, "address in use") {
			t.Fatalf("fatalf message = %q", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fatalf not called")
	}
	interruptSelf(t)
	if err := <-done; err != nil {
		t.Errorf("run() = %v", err)
	}
}

func TestMain_Success(t *testing.T) {
	stubDeps(t)
	listenAndServeCalled := make(chan bool)
	listenAndServeFunc = func(*http.Server) error {
		listenAndServeCalled <- true
		return http.ErrServerClosed
	}
	fatalf = func(string, ...any) { t.Error("fatalf must not be called on success") }
	done := make(chan struct{})
	go func() { main(); close(done) }()
	<-listenAndServeCalled
	interruptSelf(t)
	<-done
}

func TestMain_ReportsRunError(t *testing.T) {
	stubDeps(t)
	newClientFunc = func(string) (*bffrmq.Client, error) { return nil, errors.New("down") }
	prevLog := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prevLog) })
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	got := ""
	fatalf = func(format string, args ...any) { got = fmt.Sprintf(format, args...) }
	main()
	// GENERAL_STANDARDS s.4: main installs a JSON default logger.
	if _, ok := slog.Default().Handler().(*slog.JSONHandler); !ok {
		t.Errorf("default slog handler = %T, want *slog.JSONHandler", slog.Default().Handler())
	}
	if !strings.Contains(got, "down") {
		t.Fatalf("fatalf message = %q", got)
	}
}

func TestNewAuthValidator(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	if _, err := newAuthValidator(&config.Config{Auth0Domain: "t.auth0.com", Auth0Audience: "aud"}); err != nil {
		t.Fatalf("auth0 validator: %v", err)
	}
	if buf.Len() != 0 {
		t.Errorf("the Auth0 validator must not warn: %s", buf.String())
	}
	if _, err := newAuthValidator(&config.Config{AuthIssuerMode: config.IssuerModeLocal, AuthIssuerURL: "http://issuer:9000/", Auth0Audience: "aud"}); err != nil {
		t.Fatalf("local validator: %v", err)
	}
	for _, want := range []string{`"level":"WARN"`, `"issuer_url":"http://issuer:9000/"`} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("local issuer warning missing %s: %s", want, buf.String())
		}
	}
}

func TestRun_EventConsumerLoss_ExitsWithReason(t *testing.T) {
	stubDeps(t)
	lost := make(chan *amqp.Error, 1)
	newConsumerFunc = func(string, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, <-chan *amqp.Error, error) {
		return &mockConsumer{}, lost, nil
	}
	listenAndServeFunc = func(*http.Server) error { return http.ErrServerClosed }
	lost <- &amqp.Error{Code: amqp.ConnectionForced, Reason: "CONNECTION_FORCED - broker shutdown"}
	select {
	case err := <-runAsync():
		if err == nil || !strings.Contains(err.Error(), "events consumer") || !strings.Contains(err.Error(), "CONNECTION_FORCED - broker shutdown") {
			t.Fatalf("run() = %v, want the events consumer loss with its reason", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not exit on event consumer loss")
	}
}

func TestRun_EventConsumerClosedWithoutReason(t *testing.T) {
	stubDeps(t)
	lost := make(chan *amqp.Error)
	close(lost)
	newConsumerFunc = func(string, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, <-chan *amqp.Error, error) {
		return &mockConsumer{}, lost, nil
	}
	listenAndServeFunc = func(*http.Server) error { return http.ErrServerClosed }
	select {
	case err := <-runAsync():
		if err == nil || !strings.Contains(err.Error(), "without a reason") {
			t.Fatalf("run() = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not exit")
	}
}

func TestRun_DebugConsumerLoss_Exits(t *testing.T) {
	stubDeps(t)
	listenAndServeFunc = func(*http.Server) error { return http.ErrServerClosed }
	dropped := errors.New("debug consumer: broker closed the channel: Exception (320) Reason: \"CONNECTION_FORCED\"")
	debugLostFunc = func(*bffrmq.DebugSubscriber) <-chan error {
		c := make(chan error, 1)
		c <- dropped
		return c
	}
	select {
	case err := <-runAsync():
		if !errors.Is(err, dropped) {
			t.Fatalf("run() = %v, want %v", err, dropped)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not exit on debug consumer loss")
	}
}

// A shutdown failure after a broker loss must not hide the loss: the exit error
// carries both, so the restart reason stays visible.
func TestRun_BrokerLossThenShutdownError_JoinsBoth(t *testing.T) {
	stubDeps(t)
	listenAndServeFunc = func(*http.Server) error { return http.ErrServerClosed }
	shutdownFunc = func(*http.Server, context.Context) error { return errors.New("stuck") }
	lost := make(chan *amqp.Error, 1)
	lost <- &amqp.Error{Code: amqp.ConnectionForced, Reason: "CONNECTION_FORCED - broker shutdown"}
	newConsumerFunc = func(string, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, <-chan *amqp.Error, error) {
		return &mockConsumer{}, lost, nil
	}
	select {
	case err := <-runAsync():
		if err == nil || !strings.Contains(err.Error(), "CONNECTION_FORCED - broker shutdown") || !strings.Contains(err.Error(), "forced to shutdown") {
			t.Fatalf("run() = %v, want the broker loss and the shutdown error", err)
		}
		var amqpErr *amqp.Error
		if !errors.As(err, &amqpErr) {
			t.Fatalf("run() = %v, want the amqp error reachable with errors.As", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not exit")
	}
}

func runAsync() <-chan error {
	done := make(chan error, 1)
	go func() { done <- run() }()
	return done
}

func TestRun_ServesHealthProbes(t *testing.T) {
	stubDeps(t)
	// The stub client has no connection: liveness stays 200, readiness is 503.
	addr := make(chan string, 1)
	listenAndServeFunc = func(srv *http.Server) error {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		addr <- ln.Addr().String()
		return srv.Serve(ln)
	}
	done := runAsync()
	base := "http://" + <-addr
	for path, want := range map[string]int{"/healthz": http.StatusOK, "/readyz": http.StatusServiceUnavailable} {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("GET %s = %d, want %d", path, resp.StatusCode, want)
		}
	}
	interruptSelf(t)
	if err := <-done; err != nil {
		t.Fatalf("run() = %v", err)
	}
}

// serveRun starts run() with the stubbed dependencies and returns the server
// handler plus a stop func that interrupts and waits for it.
func serveRun(t *testing.T) (http.Handler, func()) {
	t.Helper()
	stubDeps(t)
	var handler http.Handler
	listening := make(chan bool)
	listenAndServeFunc = func(srv *http.Server) error {
		handler = srv.Handler
		listening <- true
		return http.ErrServerClosed
	}
	done := make(chan error, 1)
	go func() { done <- run() }()
	<-listening
	return handler, func() {
		interruptSelf(t)
		if err := <-done; err != nil {
			t.Errorf("run() = %v", err)
		}
	}
}

func get(h http.Handler, path, remote string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = remote
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestRun_RateLimitsAPIPerUserAndExemptsProbes(t *testing.T) {
	t.Setenv("RATE_LIMIT_USER_RPS", "0.001")
	t.Setenv("RATE_LIMIT_USER_BURST", "2")
	t.Setenv("RATE_LIMIT_IP_RPS", "0.001")
	t.Setenv("RATE_LIMIT_IP_BURST", "1")
	handler, stop := serveRun(t)
	defer stop()

	alice := map[string]string{"Authorization": "Bearer alice"}
	for i := 0; i < 2; i++ {
		if rr := get(handler, "/api/customers", "203.0.113.1:1", alice); rr.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d within the burst was limited", i)
		}
	}
	rr := get(handler, "/api/customers", "203.0.113.1:1", alice)
	if rr.Code != http.StatusTooManyRequests || rr.Header().Get("Retry-After") == "" {
		t.Fatalf("over the burst: %d retry-after=%q, want 429 with Retry-After", rr.Code, rr.Header().Get("Retry-After"))
	}
	if rr := get(handler, "/api/customers", "203.0.113.1:1", map[string]string{"Authorization": "Bearer bob"}); rr.Code == http.StatusTooManyRequests {
		t.Error("bob limited by alice's traffic")
	}
	// A request with an invalid token is rejected by auth (401), not counted as a user.
	if rr := get(handler, "/api/customers", "203.0.113.1:1", map[string]string{"Authorization": "Bearer bad"}); rr.Code != http.StatusUnauthorized {
		t.Errorf("invalid token: %d, want 401", rr.Code)
	}
	// Anonymous public route: per client address.
	get(handler, "/api/qualification/session/abc", "198.51.100.5:1", nil)
	if rr := get(handler, "/api/qualification/session/abc", "198.51.100.5:1", nil); rr.Code != http.StatusTooManyRequests {
		t.Errorf("anonymous second request: %d, want 429", rr.Code)
	}
	// Probes stay answerable while the same address is limited on /api.
	for i := 0; i < 5; i++ {
		if rr := get(handler, "/healthz", "198.51.100.5:1", nil); rr.Code != http.StatusOK {
			t.Fatalf("/healthz limited: %d", rr.Code)
		}
	}
}

func TestRun_LimitsFailedAuthenticationAndServesMetrics(t *testing.T) {
	t.Setenv("RATE_LIMIT_PREAUTH_RPS", "0.001")
	t.Setenv("RATE_LIMIT_PREAUTH_BURST", "2")
	handler, stop := serveRun(t)
	defer stop()

	bad := map[string]string{"Authorization": "Bearer bad"}
	for i := 0; i < 2; i++ {
		if rr := get(handler, "/api/customers", "203.0.113.9:1", bad); rr.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d, want 401", i, rr.Code)
		}
	}
	if rr := get(handler, "/api/customers", "203.0.113.9:1", bad); rr.Code != http.StatusTooManyRequests {
		t.Fatalf("third failed attempt: %d, want 429", rr.Code)
	}
	// The public route shares the address bucket; another address and the probes are not affected.
	if rr := get(handler, "/api/qualification/session/abc", "203.0.113.9:1", nil); rr.Code != http.StatusTooManyRequests {
		t.Errorf("public route from the exhausted address: %d, want 429", rr.Code)
	}
	if rr := get(handler, "/api/customers", "203.0.113.10:1", bad); rr.Code != http.StatusUnauthorized {
		t.Errorf("other address: %d, want 401", rr.Code)
	}
	if rr := get(handler, "/healthz", "203.0.113.9:1", nil); rr.Code != http.StatusOK {
		t.Errorf("/healthz: %d", rr.Code)
	}
	rr := get(handler, "/metrics", "203.0.113.9:1", nil)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `bff_rate_limit_rejected_total{scope="preauth"} 2`) {
		t.Fatalf("/metrics: %d\n%s", rr.Code, rr.Body.String())
	}
}

func TestRun_RateLimitsWebSocketConnects(t *testing.T) {
	t.Setenv("RATE_LIMIT_WS_CONNECT_RPS", "0.001")
	t.Setenv("RATE_LIMIT_WS_CONNECT_BURST", "1")
	handler, stop := serveRun(t)
	defer stop()
	for _, path := range []string{"/ws/events", "/ws/debug"} {
		get(handler, path, "203.0.113.7:1", nil) // 401: no token, but it spent the token
		rr := get(handler, path, "203.0.113.7:1", nil)
		if rr.Code != http.StatusTooManyRequests || rr.Header().Get("Retry-After") == "" {
			t.Errorf("%s second connect: %d, want 429 with Retry-After", path, rr.Code)
		}
	}
}

func TestRun_RateLimitDisabled(t *testing.T) {
	t.Setenv("RATE_LIMIT_ENABLED", "false")
	t.Setenv("RATE_LIMIT_IP_BURST", "1")
	handler, stop := serveRun(t)
	defer stop()
	for i := 0; i < 50; i++ {
		if rr := get(handler, "/api/qualification/session/abc", "198.51.100.5:1", nil); rr.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d limited although RATE_LIMIT_ENABLED=false", i)
		}
	}
}

func TestRun_RejectsInvalidRateLimitConfig(t *testing.T) {
	stubDeps(t)
	t.Setenv("RATE_LIMIT_USER_RPS", "-3")
	err := run()
	if err == nil || !strings.Contains(err.Error(), "RATE_LIMIT_USER_RPS") {
		t.Fatalf("run() = %v, want a startup error naming RATE_LIMIT_USER_RPS", err)
	}
}

// The BFF's Appointment credential carries the read, create and update scopes and nothing wider:
// a leak must not reach the work order or technician APIs (docs/architecture/API_AUTH.md).
func TestAppointmentScopeIsReadCreateAndUpdateOnly(t *testing.T) {
	want := []string{"appointment:read:any", "appointment:create:any", "appointment:update:any"}
	if got := strings.Fields(appointmentScope); !slices.Equal(got, want) {
		t.Errorf("appointmentScope = %q, want exactly %v", appointmentScope, want)
	}
}
