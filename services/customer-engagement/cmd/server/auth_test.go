package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth/apiauthtest"
	prabbit "tmf/pkg/rabbitmq"
)

const (
	messagePath = "/tmf-api/communicationManagement/v4/communicationMessage"
	accountPath = "/tmf-api/loyaltyManagement/v4/loyaltyAccount"
	ledgerPath  = "/tmf-api/loyaltyManagement/v4/loyaltyTransaction"
)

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

// Over the real service, database and broker: only the probes are open, every other path needs a
// valid token with the right scope, and a customer reads its own messages and balance only.
func TestRun_AuthenticatesAndScopesTheAPI(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "engagement_auth"), "HTTP_PORT": testProbePort}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	port := probePort()
	base := "http://127.0.0.1:" + port

	do := func(tok, path string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, base+path, nil)
		require.NoError(t, err)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		// A header naming someone else changes nothing: identity is the token's.
		req.Header.Set("X-User-ID", "mallory")
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var b struct{}
		_ = json.NewDecoder(resp.Body).Decode(&b)
		return resp.StatusCode, resp.Header.Get("X-Total-Count")
	}
	body := func(tok, path string, out any) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, base+path, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode == http.StatusOK {
			require.NoError(t, json.NewDecoder(resp.Body).Decode(out))
		}
		return resp.StatusCode
	}

	// The probes stay open.
	waitProbe(t, port, "/healthz", http.StatusOK)
	waitProbe(t, port, "/readyz", http.StatusOK)
	assert.Equal(t, http.StatusOK, probeStatus(port, "/health"))

	// Everything else is refused without a valid token: the API, an unknown path, and a token of
	// another audience.
	wrongAudience := testIssuer.Token(apiauthtest.Claims{Sub: "op", Audience: "http://elsewhere/api",
		Scopes: []string{"communication:read:any"}})
	for _, tc := range []struct{ tok, path string }{
		{"", messagePath + "?receiver.id=cust-a"}, {"", accountPath + "?relatedParty.id=cust-a"}, {"", ledgerPath + "?relatedParty.id=cust-a"},
		{"", messagePath + "/" + uuid.NewString()}, {"forged", messagePath + "?receiver.id=cust-a"},
		{wrongAudience, messagePath + "?receiver.id=cust-a"}, {"", "/no/such/path"}, {"", "/"}, {"", "/metrics"},
	} {
		code, _ := do(tc.tok, tc.path)
		assert.Equal(t, http.StatusUnauthorized, code, "%q %s", tc.tok, tc.path)
	}

	// Two customers' orders create one message each.
	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	for _, c := range []string{"cust-a", "cust-b"} {
		require.NoError(t, pub.Publish(context.Background(), "ex.domain.order", prabbit.EvtOrderManagementCreated,
			map[string]any{"sagaId": uuid.NewString(), "orderId": uuid.NewString(), "customerId": c}))
	}
	var forB []map[string]any
	require.Eventually(t, func() bool {
		forB = nil
		return body(operatorToken(), messagePath+"?receiver.id=cust-b", &forB) == http.StatusOK && len(forB) == 1
	}, 60*time.Second, 50*time.Millisecond)
	var forA []map[string]any
	require.Eventually(t, func() bool {
		forA = nil
		return body(operatorToken(), messagePath+"?receiver.id=cust-a", &forA) == http.StatusOK && len(forA) == 1
	}, 60*time.Second, 50*time.Millisecond)
	idA, idB := forA[0]["id"].(string), forB[0]["id"].(string)

	custA := testIssuer.Token(apiauthtest.Claims{Sub: "auth0|a", Customer: "cust-a",
		Scopes: []string{"communication:read", "loyalty:read"}})

	// A customer reads its own messages, with or without the filter, and its own message by id.
	for _, q := range []string{"", "?receiver.id=cust-a"} {
		var own []map[string]any
		require.Equal(t, http.StatusOK, body(custA, messagePath+q, &own))
		require.Len(t, own, 1)
		assert.Equal(t, idA, own[0]["id"])
	}
	var one map[string]any
	require.Equal(t, http.StatusOK, body(custA, messagePath+"/"+idA, &one))

	// Another customer's id, in the filter or as the record, is refused; the record answers as an
	// unknown id does.
	code, _ := do(custA, messagePath+"?receiver.id=cust-b")
	assert.Equal(t, http.StatusForbidden, code)
	code, _ = do(custA, messagePath+"?receiver.id=")
	assert.Equal(t, http.StatusBadRequest, code)
	foreign, _ := do(custA, messagePath+"/"+idB)
	unknown, _ := do(custA, messagePath+"/"+uuid.NewString())
	assert.Equal(t, http.StatusNotFound, foreign)
	assert.Equal(t, unknown, foreign)
	for _, p := range []string{accountPath, ledgerPath} {
		code, _ = do(custA, p+"?relatedParty.id=cust-b")
		assert.Equal(t, http.StatusForbidden, code, p)
		code, _ = do(custA, p)
		assert.Equal(t, http.StatusOK, code, p)
	}

	// A token without the scope is forbidden, and a customer scope without a customer reads nothing.
	code, _ = do(token("x", "loyalty:read:any"), messagePath+"?receiver.id=cust-a")
	assert.Equal(t, http.StatusForbidden, code)
	code, _ = do(token("x", "communication:read"), messagePath)
	assert.Equal(t, http.StatusForbidden, code)
}
