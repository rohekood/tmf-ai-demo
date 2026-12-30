package main

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/apiauth/apiauthtest"
)

const resourcePath = "/tmf-api/resourceInventoryManagement/v4/resource"

func TestRun_RefusesToStartWithoutAuthConfiguration(t *testing.T) {
	for name, vars := range map[string]map[string]string{
		"no issuer":          {"AUTH_ISSUER_URL": ""},
		"no audience":        {"AUTH_AUDIENCE": ""},
		"plain http in prod": {"APP_ENV": "production"},
	} {
		t.Run(name, func(t *testing.T) {
			// A database that cannot be reached: the refusal must come before it is opened.
			err := run(context.Background(), func(k string) string {
				if v, ok := vars[k]; ok {
					return v
				}
				if k == "DB_URL" {
					return "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable"
				}
				return testEnv(k)
			})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "AUTH_")
			assert.NotContains(t, err.Error(), "connect", "refused before the database is opened")
		})
	}
}

// Over the real service and database: only the probes are open, every other path needs a valid
// token with the operator scope (the read API writes nothing, so there is no audit user to take from it).
func TestRun_AuthenticatesAndAuthorisesTheAPI(t *testing.T) {
	dbURL := newDatabase(t, "resource_auth")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func(k string) string {
			switch k {
			case "DB_URL":
				return dbURL
			case "HTTP_PORT":
				return testProbePort
			}
			return testEnv(k)
		})
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	port := probePort()
	waitProbe(t, port, "/readyz", http.StatusOK)
	base := "http://127.0.0.1:" + port

	do := func(tok, method, path string) (int, []byte) {
		req, err := http.NewRequest(method, base+path, nil)
		require.NoError(t, err)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		req.Header.Set("X-User-ID", "mallory")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, raw
	}

	// The probes stay open.
	assert.Equal(t, http.StatusOK, probeStatus(port, "/healthz"))
	assert.Equal(t, http.StatusOK, probeStatus(port, "/health"))

	// Everything else is refused without a valid token, whatever the path or method.
	wrongAudience := testIssuer.Token(apiauthtest.Claims{Sub: "op", Audience: "other-audience", Scopes: []string{"resource:read:any"}})
	for _, tc := range []struct{ method, path, tok string }{
		{http.MethodGet, resourcePath, ""},
		{http.MethodGet, resourcePath, "forged"},
		{http.MethodGet, resourcePath, wrongAudience},
		{http.MethodGet, resourcePath + "/x", ""},
		{http.MethodGet, "/no/such/path", ""},
		{http.MethodGet, "/", ""},
		{http.MethodPost, "/healthz", ""},
		{http.MethodGet, "/metrics", ""},
	} {
		code, _ := do(tc.tok, tc.method, tc.path)
		assert.Equal(t, http.StatusUnauthorized, code, "%s %s", tc.method, tc.path)
	}

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	id := uuid.NewString()
	require.NoError(t, db.Table("resources").Create(map[string]any{
		"id": id, "resource_order_id": uuid.NewString(), "resource_order_item_id": "1", "pool_resource_id": "p1",
		"name": "PORT-1", "specification_id": "RS_PORT", "state": "reserved",
	}).Error)

	// Without the operator scope the token is a 403, a customer's included.
	for _, tok := range []string{token("auth0|c1", "c1"), token("auth0|c1", "c1", "resource:read"), token("op", "", "service:read:any")} {
		for _, p := range []string{resourcePath, resourcePath + "/" + id} {
			code, _ := do(tok, http.MethodGet, p)
			assert.Equal(t, http.StatusForbidden, code, p)
		}
	}

	// The operator reads the list and the one resource.
	code, _ := do(operatorToken(), http.MethodGet, resourcePath+"?resourceSpecification.id=RS_PORT")
	assert.Equal(t, http.StatusOK, code)
	code, _ = do(operatorToken(), http.MethodGet, resourcePath+"/"+id)
	assert.Equal(t, http.StatusOK, code)
	code, _ = do(operatorToken(), http.MethodGet, resourcePath+"/"+uuid.NewString())
	assert.Equal(t, http.StatusNotFound, code)
}
