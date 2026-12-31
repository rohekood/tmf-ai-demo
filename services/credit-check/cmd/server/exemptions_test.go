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

	"tmf/pkg/apiauth/apiauthtest"
	prabbit "tmf/pkg/rabbitmq"
	"tmf/services/credit-check/internal/adapter/handler"
)

func TestStandInExemptions(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want []string
		err  string
	}{
		"unset":                          {nil, nil, ""},
		"blank entries are dropped":      {map[string]string{"CREDIT_EXEMPT_CUSTOMER_IDS": " a, ,b ,"}, []string{"a", "b"}, ""},
		"allowed in staging":             {map[string]string{"CREDIT_EXEMPT_CUSTOMER_IDS": "a", "APP_ENV": "staging"}, []string{"a"}, ""},
		"empty in production":            {map[string]string{"CREDIT_EXEMPT_CUSTOMER_IDS": " , ", "APP_ENV": "production"}, nil, ""},
		"refused in production":          {map[string]string{"CREDIT_EXEMPT_CUSTOMER_IDS": "a", "APP_ENV": "production"}, nil, "refused with APP_ENV=production"},
		"refused in prod, any case":      {map[string]string{"CREDIT_EXEMPT_CUSTOMER_IDS": "a", "APP_ENV": " Prod "}, nil, "refused with APP_ENV=production"},
		"the bureau override is no help": {map[string]string{"CREDIT_EXEMPT_CUSTOMER_IDS": "a", "APP_ENV": "production", "CREDIT_BUREAU_ALLOW_STANDIN": "true"}, nil, "admin API"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := standInExemptions(bureauEnv(tc.env))
			if tc.err != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// run refuses the environment exemptions in production, and an unauthenticated admin API, at
// once, before it opens the database or the broker.
func TestRun_RefusesBeforeConnecting(t *testing.T) {
	unreachable := map[string]string{"DB_URL": "postgres://unreachable.invalid/x", "RABBITMQ_URL": "amqp://unreachable.invalid/",
		"AUTH_ISSUER_URL": "https://issuer.example/", "AUTH_AUDIENCE": "api"}
	for name, c := range map[string]struct {
		set    map[string]string
		unset  string
		reason string
	}{
		"stand-in exemptions in production": {map[string]string{"APP_ENV": "production", "CREDIT_BUREAU_ALLOW_STANDIN": "true", "CREDIT_EXEMPT_CUSTOMER_IDS": "vip"}, "", "CREDIT_EXEMPT_CUSTOMER_IDS is refused"},
		"no issuer":                         nil2("AUTH_ISSUER_URL"),
		"no audience":                       nil2("AUTH_AUDIENCE"),
		"a local issuer in production":      {map[string]string{"APP_ENV": "production", "CREDIT_BUREAU_ALLOW_STANDIN": "true", "AUTH_ISSUER_URL": "http://token-issuer:9000/"}, "", "plain-http"},
	} {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{}
			for k, v := range unreachable {
				env[k] = v
			}
			for k, v := range c.set {
				env[k] = v
			}
			delete(env, c.unset)
			err := run(context.Background(), bureauEnv(env))
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.reason)
		})
	}
}

func nil2(key string) struct {
	set    map[string]string
	unset  string
	reason string
} {
	return struct {
		set    map[string]string
		unset  string
		reason string
	}{nil, key, key}
}

func adminCall(t *testing.T, method, url, token, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// The whole path: an operator grants an exemption through the admin API, the credit check over the
// broker honours it for the currency it names, revoking it makes the customer scored (and
// refused) again, the table keeps the revoked row and the audit trigger names the operator; a
// token without the admin scope is a 403.
func TestRun_AnExemptionGrantedThroughTheAdminAPIIsHonouredUntilRevoked(t *testing.T) {
	issuer := apiauthtest.New(t)
	dbURL := newDatabase(t, "credit_exempt")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, testEnv(map[string]string{"DB_URL": dbURL, "AUTH_ISSUER_URL": issuer.URL, "AUTH_AUDIENCE": apiauthtest.Audience,
			"CREDIT_CURRENCY_LIMITS": `{"GBP":{"arrearsLargeFrom":85,"arrearsHardLimit":430,"highCommitmentFrom":215}}`}))
	}()
	port := probePort()
	waitProbe(t, port, "/readyz", http.StatusOK)
	seedHistory(t, dbURL, "('debtor', NULL, 3, 0)")
	base := "http://127.0.0.1:" + port + handler.ExemptionsPath
	admin := issuer.Token(apiauthtest.Claims{Sub: "op-1", Scopes: []string{handler.ScopeExemptionAdmin}})
	plain := issuer.Token(apiauthtest.Claims{Sub: "user-1", Customer: "debtor", Scopes: []string{"order:read"}})

	client, err := prabbit.NewRPCClient(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	decide := func(currency string) map[string]any {
		return askCreditCheck(t, client, map[string]any{"customerId": "debtor", "currency": currency, "monthlyAmount": 10})
	}
	assert.Equal(t, "declined", decide("EUR")["decision"])

	// No token, and a token without the scope, change nothing.
	status, _ := adminCall(t, "GET", base, "", "")
	assert.Equal(t, http.StatusUnauthorized, status)
	status, _ = adminCall(t, "POST", base, plain, `{"customerId":"debtor","reason":"self-service"}`)
	assert.Equal(t, http.StatusForbidden, status)
	status, _ = adminCall(t, "GET", base, plain, "")
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, "declined", decide("EUR")["decision"])

	// Grant for EUR only.
	status, body := adminCall(t, "POST", base, admin, `{"customerId":"debtor","currency":"EUR","reason":"settled by agreement 42"}`)
	require.Equal(t, http.StatusCreated, status, body)
	var granted map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &granted))
	id := granted["id"].(string)
	assert.Equal(t, "op-1", granted["grantedBy"])
	assert.Equal(t, "active", granted["status"])

	exempt := decide("EUR")
	assert.Equal(t, "approved", exempt["decision"])
	assert.Equal(t, []any{"EXEMPT_CUSTOMER"}, exempt["reasons"])
	assert.Equal(t, "declined", decide("GBP")["decision"], "an EUR exemption does not cover GBP")
	assert.Equal(t, "unsupported_currency", decide("USD")["code"], "an exempt customer in a currency with no limits is still refused")

	status, body = adminCall(t, "GET", base+"?customerId=debtor", admin, "")
	require.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, id)

	// Revoke: scored again, and the row stays.
	status, body = adminCall(t, "POST", base+"/"+id+"/revoke", admin, "")
	require.Equal(t, http.StatusOK, status, body)
	assert.Contains(t, body, `"status":"revoked"`)
	assert.Contains(t, body, `"revokedBy":"op-1"`)
	assert.Equal(t, "declined", decide("EUR")["decision"])
	status, body = adminCall(t, "GET", base+"?customerId=debtor", admin, "")
	require.Equal(t, http.StatusOK, status)
	assert.Contains(t, body, `"status":"revoked"`)

	// The probes are not behind the token.
	assert.Equal(t, http.StatusOK, probeStatus(port, "/healthz"))

	// The audit trigger names the operator.
	db := openTestDB(t, dbURL)
	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'credit_exemptions' ORDER BY action_tstamp_clk`).Scan(&users).Error)
	assert.Equal(t, []string{"op-1", "op-1"}, users)

	cancel()
	require.NoError(t, <-done)
}

// The stand-in list of the environment still approves outside production, in every currency that
// has limits (and only those).
func TestRun_StandInExemptionStillWorksOutsideProduction(t *testing.T) {
	dbURL := newDatabase(t, "credit_standin")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, testEnv(map[string]string{"DB_URL": dbURL, "APP_ENV": "staging", "CREDIT_EXEMPT_CUSTOMER_IDS": "vip", "ERASURE_REF_KEY": testRefKey}))
	}()
	waitProbe(t, probePort(), "/readyz", http.StatusOK)
	client, err := prabbit.NewRPCClient(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	assert.Equal(t, "approved", askCreditCheck(t, client, map[string]any{"customerId": "vip"})["decision"])
	assert.Equal(t, "unsupported_currency", askCreditCheck(t, client, map[string]any{"customerId": "vip", "currency": "USD"})["code"])
	cancel()
	require.NoError(t, <-done)
}
