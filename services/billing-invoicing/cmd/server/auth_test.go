package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/apiauth/apiauthtest"
)

const (
	billPath    = "/tmf-api/customerBillManagement/v4/customerBill"
	billRunPath = "/tmf-api/customerBillManagement/v4/billRun"
)

// auditUsers is the user of every audited change of a bill in the database at dbURL.
func auditUsers(t *testing.T, dbURL string) []string {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	var users []string
	require.NoError(t, db.Raw(`SELECT DISTINCT user_name FROM audit.logged_actions WHERE table_name = 'bills'`).Scan(&users).Error)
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
// token with the right scope, a customer reads its own bills only, and the audit user is the
// token's subject.
func TestRun_AuthenticatesAndAuthorisesTheAPI(t *testing.T) {
	now := time.Now().UTC()
	rating := &fakeRating{charges: map[string][]map[string]any{
		"c1": {ratedCharge("recurring", now.Add(-time.Minute), 10, 2, 0.2, "o1", "i1")},
		"c2": {ratedCharge("recurring", now.Add(-time.Minute), 20, 4, 0.2, "o2", "i1")},
	}}
	rs := httptest.NewServer(rating)
	defer rs.Close()
	dbURL := newDatabase(t, "inv_auth")
	a := startServiceOn(t, rs.URL, dbURL)
	port := a.base[len("http://127.0.0.1:"):]

	// The probes stay open.
	waitStatus(t, port, "/healthz", http.StatusOK)
	waitStatus(t, port, "/readyz", http.StatusOK)
	assert.Equal(t, http.StatusOK, status(port, "/health"))

	// Everything else is refused without a valid token: the API, an unknown path, a wrong method
	// on a probe, and a token of another audience.
	wrongAudience := testIssuer.Token(apiauthtest.Claims{Sub: "op", Audience: "other-audience", Scopes: []string{"bill:read:any", "billrun:create:any"}})
	for _, tc := range []struct{ method, url, tok string }{
		{http.MethodGet, billPath + "?billingAccount.id=c1", ""},
		{http.MethodGet, billPath + "?billingAccount.id=c1", "forged"},
		{http.MethodGet, billPath + "?billingAccount.id=c1", wrongAudience},
		{http.MethodPost, billRunPath, ""},
		{http.MethodGet, "/no/such/path", ""},
		{http.MethodGet, "/", ""},
		{http.MethodPost, "/healthz", ""},
		{http.MethodGet, "/metrics", ""},
	} {
		code, _, _ := a.doAs(tc.tok, tc.method, tc.url, `{"billingAccount":{"id":"c1"}}`)
		assert.Equal(t, http.StatusUnauthorized, code, "%s %s", tc.method, tc.url)
	}
	assert.Empty(t, auditUsers(t, dbURL), "no refused request changed anything")
	code, _ := a.run("c1", "") // the helper sends the test operator's token
	require.Equal(t, http.StatusCreated, code)
	assert.Equal(t, []string{"test-operator"}, auditUsers(t, dbURL))

	// A customer cannot run a bill run, even with every read scope.
	cust1 := token("auth0|c1", "c1", "bill:read")
	code, _, _ = a.doAs(cust1, http.MethodPost, billRunPath, `{"billingAccount":{"id":"c2"}}`)
	assert.Equal(t, http.StatusForbidden, code)
	code, _, _ = a.doAs(token("reader", "", "bill:read:any"), http.MethodPost, billRunPath, `{"billingAccount":{"id":"c2"}}`)
	assert.Equal(t, http.StatusForbidden, code)
	code, _, raw := a.doAs(operatorToken(), http.MethodGet, billPath+"?billingAccount.id=c2", "")
	require.Equal(t, http.StatusOK, code)
	assert.JSONEq(t, "[]", string(raw), "the refused runs billed nothing")

	// The operator runs c2's bill; the audit user is its subject, not the forged X-User-ID.
	op := token("auth0|operator", "", "billrun:create:any", "bill:read:any")
	code, _, raw = a.doAs(op, http.MethodPost, billRunPath, `{"billingAccount":{"id":"c2"}}`)
	require.Equal(t, http.StatusCreated, code, string(raw))
	var run struct {
		CustomerBill []struct{ ID, Href string } `json:"customerBill"`
	}
	require.NoError(t, json.Unmarshal(raw, &run))
	require.Len(t, run.CustomerBill, 1)
	c2Bill := run.CustomerBill[0].Href
	assert.Contains(t, auditUsers(t, dbURL), "auth0|operator")
	assert.NotContains(t, auditUsers(t, dbURL), "mallory")

	// c1 reads its own bills (with or without the filter) and not c2's.
	for _, q := range []string{"", "?billingAccount.id=c1"} {
		code, _, raw = a.doAs(cust1, http.MethodGet, billPath+q, "")
		require.Equal(t, http.StatusOK, code)
		var own []map[string]any
		require.NoError(t, json.Unmarshal(raw, &own))
		assert.Len(t, own, 1, q)
	}
	code, _, _ = a.doAs(cust1, http.MethodGet, billPath+"?billingAccount.id=c2", "")
	assert.Equal(t, http.StatusForbidden, code)
	code, _, _ = a.doAs(cust1, http.MethodGet, billPath+"?billingAccount.id=", "")
	assert.Equal(t, http.StatusBadRequest, code)
	code, _, foreign := a.doAs(cust1, http.MethodGet, c2Bill, "")
	assert.Equal(t, http.StatusNotFound, code, "another customer's bill is not found")
	code, _, unknown := a.doAs(cust1, http.MethodGet, billPath+"/does-not-exist", "")
	assert.Equal(t, http.StatusNotFound, code)
	assert.JSONEq(t, string(unknown), string(foreign))
	code, _, _ = a.doAs(token("auth0|c2", "c2", "bill:read"), http.MethodGet, c2Bill, "")
	assert.Equal(t, http.StatusOK, code, "its owner reads it")
}

func TestRun_RefusesToStartWithoutARatingCredential(t *testing.T) {
	for _, k := range []string{"AUTH_TOKEN_URL", "RATING_CLIENT_ID"} {
		// A database that cannot be reached: the refusal must come before it is opened.
		err := run(context.Background(), envWith(map[string]string{
			k: "", "DB_URL": "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable"}))
		require.Error(t, err, k)
		assert.ErrorContains(t, err, k+" environment variable is required", k)
		assert.NotContains(t, err.Error(), "connect", "refused before the database is opened")
	}
}

func TestRun_RefusesToStartWithoutACollectionCredential(t *testing.T) {
	for _, k := range []string{"AUTH_TOKEN_URL", "AUTH_AUDIENCE", "ACCOUNT_PAYMENT_CLIENT_ID"} {
		// A database that cannot be reached: the refusal must come before it is opened.
		err := run(context.Background(), envWith(map[string]string{
			k: "", "DB_URL": "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable"}))
		require.Error(t, err, k)
		assert.ErrorContains(t, err, k+" environment variable is required", k)
		assert.NotContains(t, err.Error(), "connect", "refused before the database is opened")
	}
	err := run(context.Background(), envWith(map[string]string{"BILL_COLLECTION_INTERVAL": "often", "DB_URL": "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable"}))
	assert.ErrorContains(t, err, "BILL_COLLECTION_INTERVAL")
	assert.NotContains(t, err.Error(), "connect")
}

// A bill run reads Rating's charges as itself: it fetches a token with the read-any scope and the
// client id from the issuer and sends it (the Rating stand-in answers 401 to anything else).
func TestRun_ABillRunReadsRatingWithItsClientCredentialsToken(t *testing.T) {
	now := time.Now().UTC()
	rating := &fakeRating{charges: map[string][]map[string]any{
		"c1": {ratedCharge("recurring", now.Add(-time.Minute), 10, 2, 0.2, "o1", "i1")},
	}}
	rs := httptest.NewServer(rating)
	defer rs.Close()
	a := startService(t, rs.URL)

	code, run := a.run("c1", "")

	require.Equal(t, http.StatusCreated, code, run)
	refused, _ := rating.served()
	assert.Zero(t, refused)
	calls, scope := testIssuer.Calls()
	assert.Positive(t, calls, "the token came from the issuer")
	assert.Equal(t, "charge:read:any", scope)
}

// A token that cannot be had is a charge source that is unavailable: the run answers 502 and bills
// nothing, and Rating is never called without a credential.
func TestRun_ATokenFailureBillsNothing(t *testing.T) {
	now := time.Now().UTC()
	rating := &fakeRating{charges: map[string][]map[string]any{
		"c1": {ratedCharge("recurring", now.Add(-time.Minute), 10, 2, 0.2, "o1", "i1")},
	}}
	rs := httptest.NewServer(rating)
	defer rs.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer broken.Close()
	dbURL := newDatabase(t, "inv_tokenfail")
	a := startServiceWith(t, dbURL, map[string]string{"RATING_URL": rs.URL, "AUTH_TOKEN_URL": broken.URL})

	code, _, raw := a.do(http.MethodPost, billRunPath, `{"billingAccount":{"id":"c1"}}`)

	assert.Equal(t, http.StatusBadGateway, code, string(raw))
	assert.Contains(t, string(raw), "chargesUnavailable")
	code, _, raw = a.do(http.MethodGet, billPath+"?billingAccount.id=c1", "")
	require.Equal(t, http.StatusOK, code)
	assert.JSONEq(t, "[]", string(raw), "nothing was billed")
	refused, calls := rating.served()
	assert.Zero(t, refused, "Rating was never called without a token")
	assert.Equal(t, 0, calls)
}
