package handler_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth/apiauthtest"
	"tmf/services/customer-engagement/internal/adapter/handler"
	"tmf/services/customer-engagement/internal/core/domain"
)

// every path of the API: the three collections and a record of each, an unknown path.
var paths = []string{
	handler.MessagePath + "?receiver.id=cust-1", handler.MessagePath + "/m-1",
	handler.AccountPath + "?relatedParty.id=cust-1", handler.AccountPath + "/a-1",
	handler.TransactionPath + "?relatedParty.id=cust-1", handler.TransactionPath + "/t-1",
	"/no/such/path", "/",
}

// untouched asserts the use case was never reached.
func untouched(t *testing.T, svc *fakeSvc) {
	t.Helper()
	assert.Empty(t, svc.gotCustomer)
	assert.Zero(t, svc.gotLim)
	assert.Zero(t, svc.gotCalls, "the use case was never called")
}

func TestEveryPathRefusesARequestWithoutAValidToken(t *testing.T) {
	good := operatorToken()
	for _, tok := range []string{"", "forged", apiauthtest.Tamper(good)} {
		for _, p := range paths {
			svc := newSvc()
			rec := getAs(serve(svc), tok, p)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "%q %s", tok, p)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), "Bearer")
			untouched(t, svc)
		}
	}
	req := httptest.NewRequest(http.MethodGet, handler.MessagePath+"?receiver.id=cust-1", nil)
	req.Header.Set("Authorization", "Basic b3BlcmF0b3I6eA==")
	rec := httptest.NewRecorder()
	serve(newSvc()).ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code, "a non-bearer scheme is no token")
}

func TestATokenWithoutTheScopeIsForbiddenBeforeTheRequestIsLookedAt(t *testing.T) {
	// Which scope reads which API: communication for messages, loyalty for accounts and the ledger.
	for name, tc := range map[string]struct {
		tok     string
		allowed func(path string) bool
	}{
		"no scope":           {customerToken("cust-1"), func(string) bool { return false }},
		"unrelated scope":    {customerToken("cust-1", "order:read"), func(string) bool { return false }},
		"own, no customer":   {token("someone", handler.ScopeMessageRead, handler.ScopeLoyaltyRead), func(string) bool { return false }},
		"operator no scopes": {token("op", "order:read:any"), func(string) bool { return false }},
		"messages only": {token("op", handler.ScopeMessageReadAny), func(p string) bool {
			return p == paths[0] || p == paths[1]
		}},
		"loyalty only": {token("op", handler.ScopeLoyaltyReadAny), func(p string) bool {
			return p != paths[0] && p != paths[1] && p != paths[6] && p != paths[7]
		}},
		"messages of a customer": {customerToken("cust-1", handler.ScopeMessageRead), func(p string) bool {
			return p == paths[0] || p == paths[1]
		}},
		"loyalty of a customer": {customerToken("cust-1", handler.ScopeLoyaltyRead), func(p string) bool {
			return p != paths[0] && p != paths[1] && p != paths[6] && p != paths[7]
		}},
	} {
		for _, p := range paths[:6] {
			svc := newSvc()
			// A malformed query and an unknown id: a caller without the scope learns nothing of either.
			rec := getAs(serve(svc), tc.tok, p+"&limit=x")
			if tc.allowed(p) {
				assert.NotEqual(t, http.StatusForbidden, rec.Code, "%s %s", name, p)
				continue
			}
			assert.Equal(t, http.StatusForbidden, rec.Code, "%s %s", name, p)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `error="insufficient_scope"`)
			assert.Contains(t, rec.Body.String(), `"code":"forbidden"`)
			untouched(t, svc)
		}
	}
	// An unknown path is a 404 for any valid token, but 401 without one (above).
	assert.Equal(t, http.StatusNotFound, getAs(serve(newSvc()), customerToken("c"), "/nope").Code)
}

func TestACustomerReadsItsOwnRecordsOnly(t *testing.T) {
	cust := customerToken("cust-1", handler.ScopeMessageRead, handler.ScopeLoyaltyRead)
	lists := []struct{ path, param string }{
		{handler.MessagePath, "receiver.id"}, {handler.AccountPath, "relatedParty.id"}, {handler.TransactionPath, "relatedParty.id"},
	}
	for _, l := range lists {
		// The filter may be left out or name the customer itself: both read the token's customer.
		for _, q := range []string{"", "?" + l.param + "=cust-1"} {
			svc := newSvc()
			rec := getAs(serve(svc), cust, l.path+q)
			require.Equal(t, http.StatusOK, rec.Code, l.path+q)
			assert.Equal(t, "cust-1", svc.gotCustomer)
		}
		// Another customer's id is refused, not an empty page, and nothing is queried.
		svc := newSvc()
		rec := getAs(serve(svc), cust, l.path+"?"+l.param+"=cust-2")
		assert.Equal(t, http.StatusForbidden, rec.Code, l.path)
		assert.Contains(t, rec.Header().Get("WWW-Authenticate"), "insufficient_scope")
		untouched(t, svc)
		// An empty filter is a 400, never "everybody".
		rec = getAs(serve(svc), cust, l.path+"?"+l.param+"=")
		assert.Equal(t, http.StatusBadRequest, rec.Code, l.path)
		untouched(t, svc)
	}

	// A record of another customer is a 404 identical to an unknown one.
	for _, p := range []string{handler.MessagePath + "/m-1", handler.AccountPath + "/a-1", handler.TransactionPath + "/t-1"} {
		svc := newSvc()
		own := getAs(serve(svc), cust, p)
		assert.Equal(t, http.StatusOK, own.Code, p)

		other := customerToken("cust-2", handler.ScopeMessageRead, handler.ScopeLoyaltyRead)
		foreign := getAs(serve(svc), other, p)
		unknownSvc := newSvc()
		unknownSvc.err = domain.ErrNotFound
		unknown := getAs(serve(unknownSvc), other, p)
		assert.Equal(t, http.StatusNotFound, foreign.Code, p)
		assert.Equal(t, unknown.Code, foreign.Code)
		assert.Equal(t, unknown.Body.String(), foreign.Body.String(), "no existence leak")
	}
}

func TestAnOperatorReadsAnyCustomer(t *testing.T) {
	op := operatorToken()
	for _, p := range []string{handler.MessagePath + "?receiver.id=cust-2", handler.AccountPath + "?relatedParty.id=cust-2", handler.TransactionPath + "?relatedParty.id=cust-2"} {
		svc := newSvc()
		require.Equal(t, http.StatusOK, getAs(serve(svc), op, p).Code, p)
		assert.Equal(t, "cust-2", svc.gotCustomer)
	}
	// Any record, whoever it belongs to, even one without a customer.
	svc := newSvc()
	svc.messages[0].CustomerID = "cust-2"
	svc.accounts[0].CustomerID = "cust-2"
	svc.txs[0].CustomerID = ""
	for _, p := range []string{handler.MessagePath + "/m-1", handler.AccountPath + "/a-1", handler.TransactionPath + "/t-1"} {
		assert.Equal(t, http.StatusOK, getAs(serve(svc), op, p).Code, p)
	}
	// An operator that also holds a plain scope is still an operator.
	both := testIssuer.Token(apiauthtest.Claims{Sub: "op-1", Customer: "cust-1",
		Scopes: []string{handler.ScopeMessageRead, handler.ScopeMessageReadAny}})
	svc = newSvc()
	require.Equal(t, http.StatusOK, getAs(serve(svc), both, handler.MessagePath+"?receiver.id=cust-9").Code)
	assert.Equal(t, "cust-9", svc.gotCustomer)
}

func TestACustomerRecordWithoutACustomerIsNobodys(t *testing.T) {
	svc := newSvc()
	svc.messages[0].CustomerID = ""
	cust := customerToken("cust-1", handler.ScopeMessageRead)
	assert.Equal(t, http.StatusNotFound, getAs(serve(svc), cust, handler.MessagePath+"/m-1").Code)
}

func TestListFailuresForACustomerMapToStatuses(t *testing.T) {
	cust := customerToken("cust-1", handler.ScopeMessageRead, handler.ScopeLoyaltyRead)
	svc := newSvc()
	svc.err = domain.ErrNotFound
	assert.Equal(t, http.StatusNotFound, getAs(serve(svc), cust, handler.MessagePath+"/m-1").Code)
	for _, q := range []string{"offset=-1", "limit=0"} {
		assert.Equal(t, http.StatusBadRequest, getAs(serve(newSvc()), cust, handler.MessagePath+"?"+q).Code, q)
		assert.Equal(t, http.StatusBadRequest, getAs(serve(newSvc()), cust, handler.TransactionPath+"?"+q).Code, q)
	}
}

func TestACustomerRepeatingTheFilterIsRefused(t *testing.T) {
	cust := customerToken("cust-1", handler.ScopeMessageRead, handler.ScopeLoyaltyRead)
	lists := []struct{ path, param string }{
		{handler.MessagePath, "receiver.id"}, {handler.AccountPath, "relatedParty.id"}, {handler.TransactionPath, "relatedParty.id"},
	}
	for _, l := range lists {
		// Both orders, and the same value twice, are one answer: 400, nothing queried.
		for _, q := range []string{
			"?" + l.param + "=cust-1&" + l.param + "=cust-2",
			"?" + l.param + "=cust-2&" + l.param + "=cust-1",
			"?" + l.param + "=cust-1&" + l.param + "=cust-1",
			"?" + l.param + "=cust-1&" + l.param + "=",
		} {
			svc := newSvc()
			rec := getAs(serve(svc), cust, l.path+q)
			assert.Equal(t, http.StatusBadRequest, rec.Code, l.path+q)
			assert.Contains(t, rec.Body.String(), "must be given once")
			untouched(t, svc)
		}
		// An operator names the customer itself; the first value is the one it asked for.
		svc := newSvc()
		require.Equal(t, http.StatusOK, getAs(serve(svc), operatorToken(), l.path+"?"+l.param+"=cust-2&"+l.param+"=cust-3").Code)
		assert.Equal(t, "cust-2", svc.gotCustomer)
	}
}

func TestTheCustomerClaimAndFilterAreComparedAsCanonicalUUIDs(t *testing.T) {
	const id = "0b7e1c3a-5d2f-4e8a-9c61-2f4a7d9e8b10"
	upper := "0B7E1C3A-5D2F-4E8A-9C61-2F4A7D9E8B10"
	for _, claim := range []string{id, upper, "{" + upper + "}", "0b7e1c3a5d2f4e8a9c612f4a7d9e8b10"} {
		cust := customerToken(claim, handler.ScopeMessageRead, handler.ScopeLoyaltyRead)
		svc := newSvc()
		svc.messages[0].CustomerID = id
		svc.accounts[0].CustomerID = id
		// The stored id is read for the claim however it is spelt, with or without the filter.
		for _, q := range []string{"", "?receiver.id=" + id, "?receiver.id=" + upper} {
			svc.gotCustomer = ""
			require.Equal(t, http.StatusOK, getAs(serve(svc), cust, handler.MessagePath+q).Code, claim+q)
			assert.Equal(t, id, svc.gotCustomer, claim+q)
		}
		assert.Equal(t, http.StatusOK, getAs(serve(svc), cust, handler.MessagePath+"/m-1").Code, claim)
		assert.Equal(t, http.StatusOK, getAs(serve(svc), cust, handler.AccountPath+"/a-1").Code, claim)
		// Another customer stays refused.
		other := newSvc()
		rec := getAs(serve(other), cust, handler.MessagePath+"?receiver.id=cust-2")
		assert.Equal(t, http.StatusForbidden, rec.Code, claim)
		untouched(t, other)
	}
	// A claim that is no uuid is compared as it is, case included.
	cust := customerToken("Cust-1", handler.ScopeMessageRead)
	svc := newSvc()
	assert.Equal(t, http.StatusOK, getAs(serve(svc), cust, handler.MessagePath).Code)
	assert.Equal(t, "Cust-1", svc.gotCustomer)
	assert.Equal(t, http.StatusNotFound, getAs(serve(svc), cust, handler.MessagePath+"/m-1").Code, "stored cust-1 is another id")
}

func send(h http.Handler, method, tok, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAWrongMethodOnAKnownPathIsA405WithAllowBehindTheTokenCheck(t *testing.T) {
	op := operatorToken()
	for _, tc := range []struct{ method, path, allow string }{
		{http.MethodPost, handler.MessagePath, "GET, HEAD"},
		{http.MethodDelete, handler.MessagePath + "/m-1", "GET, HEAD"},
		{http.MethodGet, handler.MessagePath + "/m-1/resend", "POST"},
		{http.MethodPut, handler.MessagePath + "/m-1/resend", "POST"},
		{http.MethodPatch, handler.AccountPath, "GET, HEAD"},
		{http.MethodPost, handler.AccountPath + "/a-1", "GET, HEAD"},
		{http.MethodPost, handler.TransactionPath, "GET, HEAD"},
		{http.MethodPut, handler.TransactionPath + "/t-1", "GET, HEAD"},
		{http.MethodPost, handler.DeadLetterPath, "GET, HEAD"},
		{http.MethodGet, handler.DeadLetterPath + "/o-1/replay", "POST"},
	} {
		svc := newSvc()
		// No token, a forged one: still 401, the path is not confirmed.
		assert.Equal(t, http.StatusUnauthorized, send(serve(svc), tc.method, "", tc.path).Code, tc.method+" "+tc.path)
		assert.Equal(t, http.StatusUnauthorized, send(serve(svc), tc.method, "forged", tc.path).Code, tc.method+" "+tc.path)
		// Any valid token, even one without a scope, is told the method is wrong.
		for _, tok := range []string{op, customerToken("cust-1")} {
			rec := send(serve(svc), tc.method, tok, tc.path)
			assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, tc.method+" "+tc.path)
			assert.Equal(t, tc.allow, rec.Header().Get("Allow"), tc.method+" "+tc.path)
			assert.Contains(t, rec.Body.String(), `"code":"methodNotAllowed"`)
		}
		untouched(t, svc)
	}
	// An unknown path stays 404 for any method, 401 without a token.
	for _, m := range []string{http.MethodGet, http.MethodPost} {
		rec := send(serve(newSvc()), m, op, "/no/such/path")
		assert.Equal(t, http.StatusNotFound, rec.Code)
		assert.Empty(t, rec.Header().Get("Allow"))
		assert.Equal(t, http.StatusUnauthorized, send(serve(newSvc()), m, "", "/no/such/path").Code)
	}
}

// HEAD is a GET without a body: on a POST-only path it is a 405 with Allow: POST (behind the token
// check, as any wrong method), on a GET path it reaches the handler.
func TestHEADOnAPostOnlyPathIs405AndOnAGetPathReachesTheHandler(t *testing.T) {
	op := operatorToken()
	for _, path := range []string{handler.MessagePath + "/m-1/resend", handler.DeadLetterPath + "/o-1/replay"} {
		svc := newSvc()
		assert.Equal(t, http.StatusUnauthorized, send(serve(svc), http.MethodHead, "", path).Code, "HEAD "+path)
		assert.Equal(t, http.StatusUnauthorized, send(serve(svc), http.MethodHead, "forged", path).Code, "HEAD "+path)
		for _, tok := range []string{op, customerToken("cust-1")} {
			rec := send(serve(svc), http.MethodHead, tok, path)
			assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, "HEAD "+path)
			assert.Equal(t, "POST", rec.Header().Get("Allow"), "HEAD "+path)
		}
		untouched(t, svc)
	}
	svc := newSvc()
	rec := send(serve(svc), http.MethodHead, op, handler.MessagePath+"/m-1")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"id":"m-1"`, "the get handler ran (the server drops the body of a HEAD response)")
	rec = send(serve(svc), http.MethodHead, op, handler.MessagePath+"?receiver.id=cust-2")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "cust-2", svc.gotCustomer, "the list handler ran")
	assert.Equal(t, http.StatusUnauthorized, send(serve(svc), http.MethodHead, "", handler.MessagePath).Code)
}
