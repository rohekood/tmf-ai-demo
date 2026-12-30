package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/apiauth/apiauthtest"
)

// auditUsers is the user of every audited change of a service order in the database at dbURL, oldest first.
func auditUsers(t *testing.T, dbURL string) []string {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'service_orders'
		ORDER BY action_tstamp_clk, transaction_id`).Scan(&users).Error)
	return users
}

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

// Over the real service and database: only the probes are open, every other path needs a valid
// token with the right scope, and the audit user is the token's subject.
func TestRun_AuthenticatesAndAuthorisesTheAPI(t *testing.T) {
	dbURL := newDatabase(t, "ordering_auth")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort, "SERVICE_ORDERING_RESOURCE_ALLOCATION": "false"}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	port := probePort()
	base := "http://127.0.0.1:" + port
	const (
		path       = "/tmf-api/serviceOrdering/v4/serviceOrder"
		cancelPath = "/tmf-api/serviceOrdering/v4/cancelServiceOrder"
	)
	order := `{"externalId":"po-auth-1","orderId":"po-auth-1","sagaId":"s1","customerId":"c1","serviceOrderItem":[
		{"id":"i1","action":"add","productOrderItemId":"p1","service":{"serviceSpecification":{"id":"CFS_HSI"}}}]}`

	do := func(method, url, tok, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, base+url, strings.NewReader(body))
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
		return resp.StatusCode, string(raw)
	}

	// The probes stay open.
	waitProbe(t, port, "/healthz", http.StatusOK)
	waitProbe(t, port, "/readyz", http.StatusOK)
	assert.Equal(t, http.StatusOK, probeStatus(port, "/health"))

	// Everything else is refused without a valid token: the API, an unknown path, a wrong method
	// on a probe, and a token of another audience.
	wrongAudience := testIssuer.Token(apiauthtest.Claims{Sub: "op", Audience: "http://elsewhere/api",
		Scopes: []string{"serviceorder:read:any"}})
	for _, tc := range []struct{ method, url, tok string }{
		{http.MethodGet, path, ""},
		{http.MethodGet, path, "forged"},
		{http.MethodGet, path, wrongAudience},
		{http.MethodPost, path, ""},
		{http.MethodPatch, path + "/11111111-1111-4111-8111-111111111111", ""},
		{http.MethodPost, cancelPath, ""},
		{http.MethodGet, "/no/such/path", ""},
		{http.MethodGet, "/", ""},
		{http.MethodPost, "/healthz", ""},
		{http.MethodGet, "/metrics", ""},
	} {
		code, _ := do(tc.method, tc.url, tc.tok, order)
		assert.Equal(t, http.StatusUnauthorized, code, "%s %s", tc.method, tc.url)
	}
	code, body := do(http.MethodGet, path, operatorToken(), "")
	require.Equal(t, http.StatusOK, code, body)
	assert.JSONEq(t, "[]", body, "a refused create left nothing behind")

	// A token without the scope is forbidden, and nothing changes.
	reader := token("reader", "serviceorder:read:any")
	code, _ = do(http.MethodPost, path, reader, order)
	assert.Equal(t, http.StatusForbidden, code)
	fulfilment := token("fulfilment-client", "serviceorder:create:any", "serviceorder:update:any", "serviceorder:cancel:any")
	code, _ = do(http.MethodGet, path, fulfilment, "")
	assert.Equal(t, http.StatusForbidden, code, "the fulfilment identity does not read")

	// The fulfilment identity creates, moves and cancels; the audit user is its subject, not X-User-ID.
	code, body = do(http.MethodPost, path, fulfilment, order)
	require.Equal(t, http.StatusCreated, code, body)
	var o struct{ ID string }
	require.NoError(t, json.Unmarshal([]byte(body), &o))
	code, _ = do(http.MethodPatch, path+"/"+o.ID, reader, `{"state":"inProgress"}`)
	assert.Equal(t, http.StatusForbidden, code, "reading is not updating")
	code, _ = do(http.MethodPost, cancelPath, reader, `{"serviceOrder":{"id":"`+o.ID+`"}}`)
	assert.Equal(t, http.StatusForbidden, code, "reading is not cancelling")
	code, body = do(http.MethodPatch, path+"/"+o.ID, fulfilment, `{"state":"inProgress"}`)
	require.Equal(t, http.StatusOK, code, body)
	code, _ = do(http.MethodGet, path+"/"+o.ID, reader, "")
	assert.Equal(t, http.StatusOK, code)
	code, body = do(http.MethodPost, cancelPath, fulfilment, `{"serviceOrder":{"id":"`+o.ID+`"}}`)
	require.Equal(t, http.StatusCreated, code, body)

	users := auditUsers(t, dbURL)
	require.NotEmpty(t, users)
	for _, u := range users {
		assert.Equal(t, "fulfilment-client", u)
	}
}
