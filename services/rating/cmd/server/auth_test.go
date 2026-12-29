package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/apiauth/apiauthtest"
)

const chargePath = "/tmf-api/customerBillManagement/v4/appliedCustomerBillingRate"

func TestRun_RefusesToStartWithoutAuthConfiguration(t *testing.T) {
	for name, vars := range map[string]map[string]string{
		"no issuer":          {"AUTH_ISSUER_URL": ""},
		"no audience":        {"AUTH_AUDIENCE": ""},
		"plain http in prod": {"APP_ENV": "production"},
	} {
		t.Run(name, func(t *testing.T) {
			// A database that cannot be reached: the refusal must come before it is opened.
			vars["DB_URL"] = "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable"
			err := run(context.Background(), envWith(vars))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "AUTH_")
			assert.NotContains(t, err.Error(), "connect", "refused before the database is opened")
		})
	}
}

// insertCharge stores one charge of customer straight into the service's database.
func insertCharge(t *testing.T, db *gorm.DB, customer string) string {
	t.Helper()
	id := uuid.NewString()
	require.NoError(t, db.Table("charges").Create(map[string]any{
		"id": id, "customer_id": customer, "order_id": uuid.NewString(), "item_key": "i1", "offering_id": "off-1",
		"type": "recurring", "quantity": 1, "unit_minor": 1000, "net_minor": 1000, "tax_rate": "0.2000",
		"tax_minor": 200, "gross_minor": 1200, "currency": "EUR", "billed": false, "rated_at": time.Now().UTC(),
	}).Error)
	return id
}

// Over the real service and database: only the probes are open, every other path needs a valid
// token with the right scope, and a customer reads its own charges only.
func TestRun_AuthenticatesAndAuthorisesTheAPI(t *testing.T) {
	dbURL := newDatabase(t, "rating_auth")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort})) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	port := probePort()
	waitProbe(t, port, "/readyz", http.StatusOK)
	base := "http://127.0.0.1:" + port

	do := func(tok, method, path string) (int, http.Header, []byte) {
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
		return resp.StatusCode, resp.Header, raw
	}

	// The probes stay open.
	assert.Equal(t, http.StatusOK, probeStatus(port, "/healthz"))
	assert.Equal(t, http.StatusOK, probeStatus(port, "/health"))

	// Everything else is refused without a valid token, whatever the path or method.
	wrongAudience := testIssuer.Token(apiauthtest.Claims{Sub: "op", Audience: "other-audience", Scopes: []string{"charge:read:any"}})
	for _, tc := range []struct{ method, path, tok string }{
		{http.MethodGet, chargePath + "?billingAccount.id=c1", ""},
		{http.MethodGet, chargePath + "?billingAccount.id=c1", "forged"},
		{http.MethodGet, chargePath + "?billingAccount.id=c1", wrongAudience},
		{http.MethodGet, chargePath + "/x", ""},
		{http.MethodGet, "/no/such/path", ""},
		{http.MethodGet, "/", ""},
		{http.MethodPost, "/healthz", ""},
		{http.MethodGet, "/metrics", ""},
	} {
		code, _, _ := do(tc.tok, tc.method, tc.path)
		assert.Equal(t, http.StatusUnauthorized, code, "%s %s", tc.method, tc.path)
	}

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	c1Charge, c2Charge := insertCharge(t, db, "c1"), insertCharge(t, db, "c2")

	own := token("auth0|c1", "c1", "charge:read")
	list := func(tok, query string) (int, []map[string]any) {
		code, _, raw := do(tok, http.MethodGet, chargePath+query)
		var out []map[string]any
		if code == http.StatusOK {
			require.NoError(t, json.Unmarshal(raw, &out))
		}
		return code, out
	}

	// A customer reads its own charges with or without the filter, never another's.
	for _, q := range []string{"", "?billingAccount.id=c1"} {
		code, out := list(own, q)
		require.Equal(t, http.StatusOK, code, q)
		require.Len(t, out, 1, q)
		assert.Equal(t, c1Charge, out[0]["id"])
	}
	code, _ := list(own, "?billingAccount.id=c2")
	assert.Equal(t, http.StatusForbidden, code)
	code, _ = list(own, "?billingAccount.id=")
	assert.Equal(t, http.StatusBadRequest, code)
	code, _, foreign := do(own, http.MethodGet, chargePath+"/"+c2Charge)
	assert.Equal(t, http.StatusNotFound, code, "another customer's charge is not found")
	code, _, unknown := do(own, http.MethodGet, chargePath+"/"+uuid.NewString())
	assert.Equal(t, http.StatusNotFound, code)
	assert.Equal(t, strings.ReplaceAll(string(unknown), "\n", ""), strings.ReplaceAll(string(foreign), "\n", ""))
	code, _, _ = do(own, http.MethodGet, chargePath+"/"+c1Charge)
	assert.Equal(t, http.StatusOK, code, "its owner reads it")

	// No scope is a 403; the operator reads any account and one charge of any.
	code, _ = list(token("auth0|c1", "c1"), "")
	assert.Equal(t, http.StatusForbidden, code)
	code, out := list(operatorToken(), "?billingAccount.id=c2")
	require.Equal(t, http.StatusOK, code)
	require.Len(t, out, 1)
	assert.Equal(t, c2Charge, out[0]["id"])
	code, _, _ = do(operatorToken(), http.MethodGet, chargePath+"/"+c1Charge)
	assert.Equal(t, http.StatusOK, code)
}
