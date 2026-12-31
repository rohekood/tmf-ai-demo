package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go/modules/rabbitmq"

	"tmf/pkg/health"
	"tmf/pkg/porttest"
)

func TestMain(m *testing.M) {
	defaultPort = porttest.Sentinel
	listen = kernelAssignedPort(listen)
	os.Exit(m.Run())
}

// kernelAssignedPort wraps the bind so the address ":"+porttest.Sentinel binds port 0.
func kernelAssignedPort(l func(string, http.Handler) (*health.Server, error)) func(string, http.Handler) (*health.Server, error) {
	return func(addr string, h http.Handler) (*health.Server, error) { return l(porttest.Rewrite(addr), h) }
}

// boundPort makes the next run report the port its server bound.
func boundPort(t *testing.T) func() string {
	t.Helper()
	bound := porttest.NewBound()
	old := listen
	listen = func(addr string, h http.Handler) (*health.Server, error) {
		srv, err := old(addr, h)
		if err == nil {
			bound.Record(srv.Addr())
		}
		return srv, err
	}
	t.Cleanup(func() { listen = old })
	return func() string { t.Helper(); return bound.Wait(t, "http server") }
}

// fakeClient answers the catalog and customer queries from a table, like the real services do.
type fakeClient struct {
	replies map[string]string
	closed  bool
	mu      sync.Mutex
	calls   map[string]int
}

func (f *fakeClient) count(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[key]
}

func (f *fakeClient) RequestToExchange(_ context.Context, _, key string, _ any) ([]byte, error) {
	f.mu.Lock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[key]++
	f.mu.Unlock()
	r, ok := f.replies[key]
	if !ok {
		return nil, errors.New("no route for " + key)
	}
	return []byte(r), nil
}
func (f *fakeClient) Connection() *amqp.Connection { return nil }
func (f *fakeClient) Close() error                 { f.closed = true; return nil }

func useClient(t *testing.T, c rpcClient, err error) {
	t.Helper()
	orig := newRPCClient
	newRPCClient = func(string) (rpcClient, error) { return c, err }
	t.Cleanup(func() { newRPCClient = orig })
}

// defaultEnv is the service credential every run needs; a test overrides or empties a key.
var defaultEnv = map[string]string{
	"AUTH_TOKEN_URL": "http://issuer.invalid/token", "AUTH_AUDIENCE": "http://localhost/api",
	"PRODUCT_INVENTORY_CLIENT_ID": "recommendation",
}

func env(extra map[string]string) func(string) string {
	return func(k string) string {
		if v, ok := extra[k]; ok {
			return v
		}
		return defaultEnv[k]
	}
}

func status(t *testing.T, url string) int {
	t.Helper()
	resp, err := http.Get(url)
	require.NoError(t, err)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// issuer is a token endpoint that grants the client-credentials request it expects, and records it.
func issuer(t *testing.T, form *url.Values) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		*form = r.PostForm
		_, _ = w.Write([]byte(`{"access_token":"svc-token","expires_in":3600}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/token"
}

func TestRun_RefusesToStartWithoutTheServiceCredential(t *testing.T) {
	for _, k := range []string{"AUTH_TOKEN_URL", "AUTH_AUDIENCE", "PRODUCT_INVENTORY_CLIENT_ID"} {
		err := run(context.Background(), env(map[string]string{k: ""}))
		require.Error(t, err, k)
		assert.Contains(t, err.Error(), k)
	}
}

func TestRun_ServesRecommendationsEndToEnd(t *testing.T) {
	var form url.Values
	tokenURL := issuer(t, &form)
	var holdingsCalls atomic.Int32
	var holdingsAuth atomic.Value
	inv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		holdingsCalls.Add(1)
		holdingsAuth.Store(r.Header.Get("Authorization"))
		assert.Equal(t, "Bearer svc-token", r.Header.Get("Authorization"), "Product Inventory is read with the service token")
		assert.Equal(t, "c-1", r.URL.Query().Get("relatedParty.id"))
		_, _ = w.Write([]byte(`[{"status":"created","productOffering":{"id":"fiber-500"}}]`))
	}))
	defer inv.Close()
	client := &fakeClient{replies: map[string]string{
		"query.customer.get":          `{"id":"c-1","tier":"Standard","status":"Active"}`,
		"query.catalog.category.list": `[{"id":"k1","name":"Fiber"},{"id":"k2","name":"Devices"}]`,
		"query.catalog.offering.list": `[
		  {"id":"fiber-500","name":"Fiber 500","lifecycleStatus":"Active","isSellable":true,"categoryIds":["k1"],"productOfferingPrice":[{"priceType":"recurring","price":{"value":29.9,"unit":"EUR"}}]},
		  {"id":"fiber-1000","name":"Fiber 1000","lifecycleStatus":"Active","isSellable":true,"categoryIds":["k1"],"productOfferingPrice":[{"priceType":"recurring","price":{"value":49.9,"unit":"EUR"}}]},
		  {"id":"router","name":"Router","lifecycleStatus":"Active","isSellable":true,"categoryIds":["k2"],"productOfferingPrice":[{"priceType":"recurring","price":{"value":4.9,"unit":"EUR"}}]}]`,
	}}
	useClient(t, client, nil)
	port := boundPort(t)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, env(map[string]string{"PRODUCT_INVENTORY_URL": inv.URL, "AUTH_TOKEN_URL": tokenURL}))
	}()
	base := "http://127.0.0.1:" + port()

	resp, err := http.Post(base+"/tmf-api/recommendationManagement/v4/queryProductRecommendation", "application/json",
		strings.NewReader(`{"relatedParty":[{"id":"c-1","role":"customer"}]}`))
	require.NoError(t, err)
	var out struct {
		Items []struct {
			Offering struct{ ID string } `json:"productOffering"`
			Code     string              `json:"reasonCode"`
		} `json:"recommendationItem"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	_ = resp.Body.Close()
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.Len(t, out.Items, 2)
	assert.Equal(t, "fiber-1000", out.Items[0].Offering.ID)
	assert.Equal(t, "UPSELL_NEXT_TIER", out.Items[0].Code)
	assert.Equal(t, "router", out.Items[1].Offering.ID)
	assert.Equal(t, int32(1), holdingsCalls.Load(), "the holdings read reached Product Inventory exactly once")
	assert.Equal(t, "Bearer svc-token", holdingsAuth.Load(), "and carried the service token")
	assert.Equal(t, "client_credentials", form.Get("grant_type"))
	assert.Equal(t, "recommendation", form.Get("client_id"))
	assert.Equal(t, "product:read:any", form.Get("scope"))
	assert.Equal(t, "http://localhost/api", form.Get("audience"))

	// The probes: liveness is up; readiness is down here because the fake has no broker connection.
	assert.Equal(t, http.StatusOK, status(t, base+"/healthz"))
	assert.Equal(t, http.StatusServiceUnavailable, status(t, base+"/readyz"))

	cancel()
	require.NoError(t, <-done)
	assert.True(t, client.closed, "the RPC client is closed on shutdown")
}

func TestRun_RejectsAnInvalidPort(t *testing.T) {
	err := run(context.Background(), env(map[string]string{"HTTP_PORT": "0"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid HTTP_PORT")
}

func TestRun_BrokerConnectionFails(t *testing.T) {
	useClient(t, nil, errors.New("broker down"))
	err := run(context.Background(), env(nil))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
}

func TestRun_DefaultsTheBrokerURL(t *testing.T) {
	var got string
	orig := newRPCClient
	newRPCClient = func(url string) (rpcClient, error) { got = url; return nil, errors.New("stop here") }
	defer func() { newRPCClient = orig }()
	require.Error(t, run(context.Background(), env(nil)))
	assert.Equal(t, "amqp://guest:guest@localhost:5672/", got)
	require.Error(t, run(context.Background(), env(map[string]string{"RABBITMQ_URL": "amqp://x"})))
	assert.Equal(t, "amqp://x", got)
}

func TestRun_FailsWhenThePortIsTaken(t *testing.T) {
	useClient(t, &fakeClient{}, nil)
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, env(nil)) }()
	taken := port()

	err := run(context.Background(), env(map[string]string{"HTTP_PORT": taken}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to start http server")
	cancel()
	require.NoError(t, <-done)
}

func TestOrDefault(t *testing.T) {
	assert.Equal(t, "d", orDefault("", "d"))
	assert.Equal(t, "v", orDefault("v", "d"))
}

func TestNewID(t *testing.T) {
	a := newID()
	assert.Len(t, a, 32)
	assert.NotEqual(t, a, newID())
}

func TestMain_Signal(t *testing.T) {
	useClient(t, &fakeClient{}, nil)
	for k, v := range defaultEnv {
		t.Setenv(k, v)
	}
	go func() {
		time.Sleep(500 * time.Millisecond)
		if p, err := os.FindProcess(os.Getpid()); err == nil {
			_ = p.Signal(os.Interrupt)
		}
	}()
	main()
}

func TestMain_FatalErrorExitsWithOne(t *testing.T) {
	_ = os.Setenv("HTTP_PORT", "not-a-port")
	t.Cleanup(func() { _ = os.Unsetenv("HTTP_PORT") })
	code := -1
	orig := exit
	exit = func(c int) { code = c }
	defer func() { exit = orig }()

	main()
	assert.Equal(t, 1, code)
}

// The production client: it fails to connect to a dead broker, and connects to a real one
// (the container is terminated by the test).
func TestNewRPCClient(t *testing.T) {
	_, err := newRPCClient("amqp://guest:guest@127.0.0.1:1/")
	require.Error(t, err)

	ctx := context.Background()
	rmq, err := rabbitmq.Run(ctx, "rabbitmq:3.12-management-alpine")
	require.NoError(t, err)
	t.Cleanup(func() { _ = rmq.Terminate(ctx) })
	url, err := rmq.AmqpURL(ctx)
	require.NoError(t, err)

	c, err := newRPCClient(url)
	require.NoError(t, err)
	assert.NotNil(t, c.Connection())
	require.NoError(t, c.Close())
}

// The catalog read is cached for CATALOG_CACHE_TTL (default 30s): two requests read it once; a
// ttl of 0 reads it for every request.
func TestRun_CachesTheCatalogRead(t *testing.T) {
	for name, tc := range map[string]struct {
		ttl  string
		want int
	}{"default ttl": {"", 1}, "ttl 0 disables": {"0", 2}} {
		t.Run(name, func(t *testing.T) {
			inv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[]`)) }))
			defer inv.Close()
			var form url.Values
			tokenURL := issuer(t, &form)
			client := &fakeClient{replies: map[string]string{
				"query.customer.get":          `{"id":"c-1","tier":"Standard","status":"Active"}`,
				"query.catalog.category.list": `[{"id":"k1","name":"Fiber"}]`,
				"query.catalog.offering.list": `[{"id":"f","name":"F","lifecycleStatus":"Active","isSellable":true,"categoryIds":["k1"],"productOfferingPrice":[{"priceType":"recurring","price":{"value":9,"unit":"EUR"}}]}]`,
			}}
			useClient(t, client, nil)
			port := boundPort(t)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- run(ctx, env(map[string]string{"PRODUCT_INVENTORY_URL": inv.URL, "AUTH_TOKEN_URL": tokenURL, "CATALOG_CACHE_TTL": tc.ttl}))
			}()
			base := "http://127.0.0.1:" + port()
			for range 2 {
				resp, err := http.Post(base+"/tmf-api/recommendationManagement/v4/queryProductRecommendation", "application/json",
					strings.NewReader(`{"relatedParty":[{"id":"c-1","role":"customer"}]}`))
				require.NoError(t, err)
				_ = resp.Body.Close()
				require.Equal(t, http.StatusCreated, resp.StatusCode)
			}
			assert.Equal(t, tc.want, client.count("query.catalog.offering.list"))
			cancel()
			require.NoError(t, <-done)
		})
	}
}

func TestRun_RejectsAnInvalidCatalogCacheTTL(t *testing.T) {
	for _, v := range []string{"soon", "-1s"} {
		err := run(context.Background(), env(map[string]string{"CATALOG_CACHE_TTL": v}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid CATALOG_CACHE_TTL")
	}
}
