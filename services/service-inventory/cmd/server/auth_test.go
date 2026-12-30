package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/apiauth/apiauthtest"
)

const servicePath = "/tmf-api/serviceInventory/v4/service"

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

// insertService stores one service of customer straight into the service's database.
func insertService(t *testing.T, db *gorm.DB, customer string) string {
	t.Helper()
	id := uuid.NewString()
	require.NoError(t, db.Table("services").Create(map[string]any{
		"id": id, "customer_id": customer, "service_order_id": uuid.NewString(), "service_order_item_id": "1",
		"product_order_id": uuid.NewString(), "specification_id": "CFS_HSI", "state": "active",
	}).Error)
	return id
}

// Over the real service and database: only the probes are open, every other path needs a valid
// token with the right scope, and a customer reads its own services only.
func TestRun_AuthenticatesAndAuthorisesTheAPI(t *testing.T) {
	dbURL := newDatabase(t, "service_auth")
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
	wrongAudience := testIssuer.Token(apiauthtest.Claims{Sub: "op", Audience: "other-audience", Scopes: []string{"service:read:any"}})
	for _, tc := range []struct{ method, path, tok string }{
		{http.MethodGet, servicePath + "?relatedParty.id=c1", ""},
		{http.MethodGet, servicePath + "?relatedParty.id=c1", "forged"},
		{http.MethodGet, servicePath + "?relatedParty.id=c1", wrongAudience},
		{http.MethodGet, servicePath + "/x", ""},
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
	c1Service, c2Service := insertService(t, db, "c1"), insertService(t, db, "c2")

	own := token("auth0|c1", "c1", "service:read")
	list := func(tok, query string) (int, []map[string]any) {
		code, raw := do(tok, http.MethodGet, servicePath+query)
		var out []map[string]any
		if code == http.StatusOK {
			require.NoError(t, json.Unmarshal(raw, &out))
		}
		return code, out
	}

	// A customer reads its own services with or without the filter, never another's.
	for _, q := range []string{"", "?relatedParty.id=c1"} {
		code, out := list(own, q)
		require.Equal(t, http.StatusOK, code, q)
		require.Len(t, out, 1, q)
		assert.Equal(t, c1Service, out[0]["id"])
	}
	code, _ := list(own, "?relatedParty.id=c2")
	assert.Equal(t, http.StatusForbidden, code)
	code, _ = list(own, "?relatedParty.id=")
	assert.Equal(t, http.StatusBadRequest, code)
	code, foreign := do(own, http.MethodGet, servicePath+"/"+c2Service)
	assert.Equal(t, http.StatusNotFound, code, "another customer's service is not found")
	code, unknown := do(own, http.MethodGet, servicePath+"/"+uuid.NewString())
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, strings.ReplaceAll(string(unknown), "\n", ""), strings.ReplaceAll(string(foreign), "\n", ""))
	code, _ = do(own, http.MethodGet, servicePath+"/"+c1Service)
	assert.Equal(t, http.StatusOK, code, "its owner reads it")

	// No scope is a 403; the operator reads any customer's services and one service of any.
	code, _ = list(token("auth0|c1", "c1"), "")
	assert.Equal(t, http.StatusForbidden, code)
	code, out := list(operatorToken(), "?relatedParty.id=c2")
	require.Equal(t, http.StatusOK, code)
	require.Len(t, out, 1)
	assert.Equal(t, c2Service, out[0]["id"])
	code, _ = do(operatorToken(), http.MethodGet, servicePath+"/"+c1Service)
	assert.Equal(t, http.StatusOK, code)
}
