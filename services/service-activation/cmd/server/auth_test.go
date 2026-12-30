package main

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth/apiauthtest"
)

const (
	monitorPath = "/tmf-api/serviceActivationAndConfiguration/v4/monitor"
	testPath    = "/tmf-api/serviceTest/v1/serviceTest"
)

func TestRun_RefusesToStartWithoutAuthConfiguration(t *testing.T) {
	for name, vars := range map[string]map[string]string{
		"no issuer":          {"AUTH_ISSUER_URL": ""},
		"no audience":        {"AUTH_AUDIENCE": ""},
		"plain http in prod": {"APP_ENV": "production"},
	} {
		t.Run(name, func(t *testing.T) {
			// A database and a broker that cannot be reached: the refusal must come before either is opened.
			vars["DB_URL"] = "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable"
			vars["RABBITMQ_URL"] = "amqp://nobody:x@127.0.0.1:1/"
			err := run(context.Background(), envWith(vars))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "AUTH_")
			assert.NotContains(t, err.Error(), "connect", "refused before the database is opened")
		})
	}
}

// Over the real service: only the exact GET probes are open; every other path needs a valid token
// holding the route's scope.
func TestRun_AuthenticatesAndAuthorisesTheAPI(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "activation_auth"), "HTTP_PORT": testProbePort}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + probePort()

	do := func(tok, method, path string) int {
		req, err := http.NewRequest(method, base+path, nil)
		require.NoError(t, err)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		req.Header.Set("X-User-ID", "mallory")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}

	for _, p := range []string{"/healthz", "/readyz", "/health"} {
		assert.Equal(t, http.StatusOK, do("", http.MethodGet, p), p)
	}

	wrongAudience := testIssuer.Token(apiauthtest.Claims{Sub: "op", Audience: "other-audience", Scopes: allScopes})
	for _, tc := range []struct{ method, path, tok string }{
		{http.MethodGet, monitorPath, ""},
		{http.MethodGet, testPath, "forged"},
		{http.MethodGet, monitorPath, wrongAudience},
		{http.MethodGet, "/no/such/path", ""},
		{http.MethodGet, "/", ""},
		{http.MethodPost, "/healthz", ""},
		{http.MethodGet, "/healthz/", ""},
		{http.MethodGet, "/metrics", ""},
	} {
		assert.Equal(t, http.StatusUnauthorized, do(tc.tok, tc.method, tc.path), "%s %s", tc.method, tc.path)
	}

	monitorOnly := token("a", "serviceactivation:read:any")
	testOnly := token("b", "servicetest:read:any")
	assert.Equal(t, http.StatusOK, do(monitorOnly, http.MethodGet, monitorPath))
	assert.Equal(t, http.StatusForbidden, do(monitorOnly, http.MethodGet, testPath))
	assert.Equal(t, http.StatusOK, do(testOnly, http.MethodGet, testPath))
	assert.Equal(t, http.StatusForbidden, do(testOnly, http.MethodGet, monitorPath))
	assert.Equal(t, http.StatusForbidden, do(token("c1", "service:read"), http.MethodGet, monitorPath))
	assert.Equal(t, http.StatusOK, do(operatorToken(), http.MethodGet, monitorPath))
}
