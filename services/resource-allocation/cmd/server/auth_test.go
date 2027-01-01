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

const (
	orderPath = "/tmf-api/resourceOrderingManagement/v4/resourceOrder"
	poolPath  = "/tmf-api/resourcePoolManagement/v1/pool"
)

func TestRun_RefusesToStartWithoutAuthConfiguration(t *testing.T) {
	for name, vars := range map[string]map[string]string{
		"no issuer":          {"AUTH_ISSUER_URL": ""},
		"no audience":        {"AUTH_AUDIENCE": ""},
		"plain http in prod": {"APP_ENV": "production", "RESOURCE_INVENTORY_ALLOW_STANDIN": "true", "RESOURCE_STANDIN_SEED_POOLS": "false"},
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

// Over the real service and database: only the exact GET probes are open; every other path needs a
// valid token, and the audit user of a change is the token's subject, never X-User-ID.
const uuidZero = "00000000-0000-4000-8000-000000000000"

func TestRun_AuthenticatesAndAuthorisesTheAPI(t *testing.T) {
	dbURL := newDatabase(t, "allocation_auth")
	base, stop := runUntilServing(t, map[string]string{"DB_URL": dbURL})
	defer func() { require.NoError(t, stop()) }()

	doBody := func(tok, method, path, body string) (int, []byte) {
		req, err := http.NewRequest(method, base+path, strings.NewReader(body))
		require.NoError(t, err)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-User-ID", "mallory")
		resp, err := anonymousClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	do := func(tok, method, path, body string) int {
		code, _ := doBody(tok, method, path, body)
		return code
	}

	// The probes stay open.
	for _, p := range []string{"/healthz", "/readyz", "/health"} {
		assert.Equal(t, http.StatusOK, do("", http.MethodGet, p, ""), p)
	}

	// Everything else is refused without a valid token, whatever the path or method.
	wrongAudience := testIssuer.Token(apiauthtest.Claims{Sub: "op", Audience: "other-audience", Scopes: allScopes})
	for _, tc := range []struct{ method, path, tok string }{
		{http.MethodGet, orderPath, ""},
		{http.MethodPost, orderPath, "forged"},
		{http.MethodGet, poolPath, wrongAudience},
		{http.MethodPost, poolPath + "/RS_PORT/resource", ""},
		{http.MethodPost, poolPath + "/RS_PORT/resource/" + uuidZero + "/retire", ""},
		{http.MethodPost, poolPath + "/RS_PORT/resource/" + uuidZero + "/retire", "forged"},
		{http.MethodGet, "/no/such/path", ""},
		{http.MethodGet, "/", ""},
		{http.MethodPost, "/healthz", ""},
		{http.MethodGet, "/metrics", ""},
	} {
		assert.Equal(t, http.StatusUnauthorized, do(tc.tok, tc.method, tc.path, "{}"), "%s %s", tc.method, tc.path)
	}

	// Without the route's scope the token is a 403: the fulfilment identity may allocate but not
	// administer the pools or read them.
	fulfilment := token("fulfilment-svc", "resourceorder:create:any", "resourceorder:cancel:any")
	assert.Equal(t, http.StatusForbidden, do(fulfilment, http.MethodPost, poolPath+"/RS_PORT/resource", `{"name":"P-1"}`))
	assert.Equal(t, http.StatusForbidden, do(fulfilment, http.MethodGet, poolPath, ""))
	assert.Equal(t, http.StatusForbidden, do(fulfilment, http.MethodGet, poolPath+"/RS_PORT/resource", ""))
	assert.Equal(t, http.StatusForbidden, do(fulfilment, http.MethodPost, poolPath+"/RS_PORT/resource/"+uuidZero+"/retire", ""))
	assert.Equal(t, http.StatusForbidden, do(fulfilment, http.MethodGet, orderPath, ""))
	assert.Equal(t, http.StatusForbidden, do(token("c1", "order:read"), http.MethodPost, orderPath, "{}"))

	// The fulfilment identity allocates; the audit trail names it, not the header's mallory.
	body := `{"externalId":"auth-1","orderItem":[{"id":"1","action":"add","resource":{"resourceSpecification":{"id":"RS_PORT"}}}]}`
	assert.Equal(t, http.StatusCreated, do(fulfilment, http.MethodPost, orderPath, body))
	// An operator administers a pool.
	op := token("auth0|operator-7", "resourcepool:manage:any")
	assert.Equal(t, http.StatusCreated, do(op, http.MethodPost, poolPath+"/RS_PORT/resource", `{"name":"OLT-AUTH/1/1"}`))

	// A second operator, a reader only, lists the pool but cannot retire: the retirement is
	// refused (403) and the first operator's is the one the audit trail names.
	reader := token("auth0|reader-3", "resourcepool:read:any")
	code, list := doBody(reader, http.MethodGet, poolPath+"/RS_PORT/resource?limit=500", "")
	require.Equal(t, http.StatusOK, code)
	var resources []struct{ ID, Name string }
	require.NoError(t, json.Unmarshal(list, &resources))
	var id string
	for _, r := range resources {
		if r.Name == "OLT-AUTH/1/1" {
			id = r.ID
		}
	}
	require.NotEmpty(t, id)
	assert.Equal(t, http.StatusForbidden, do(reader, http.MethodPost, poolPath+"/RS_PORT/resource/"+id+"/retire", ""))
	assert.Equal(t, http.StatusForbidden, do(reader, http.MethodPost, poolPath+"/RS_PORT/resource", `{"name":"OLT-AUTH/1/2"}`), "a reader cannot add either")
	// Manage does not imply read: a manage-only token is refused the administration list.
	assert.Equal(t, http.StatusForbidden, do(op, http.MethodGet, poolPath+"/RS_PORT/resource", ""))
	assert.Equal(t, http.StatusOK, do(token("auth0|operator-8", "resourcepool:manage:any"), http.MethodPost, poolPath+"/RS_PORT/resource/"+id+"/retire", ""))

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	var order, item, retired []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'resource_orders' AND action = 'I'`).Scan(&order).Error)
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'pool_items' AND action = 'I' AND new_data->>'value' = 'OLT-AUTH/1/1'`).Scan(&item).Error)
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'pool_items' AND action = 'U' AND new_data->>'retired_at' IS NOT NULL AND new_data->>'id' = ?`, id).Scan(&retired).Error)
	assert.Equal(t, []string{"auth0|operator-8"}, retired, "the audit trail names the operator who retired it, not the database role or X-User-ID")
	assert.Equal(t, []string{"fulfilment-svc"}, order)
	assert.Equal(t, []string{"auth0|operator-7"}, item)
}
