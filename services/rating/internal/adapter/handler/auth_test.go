package handler_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth/apiauthtest"
	"tmf/services/rating/internal/adapter/handler"
	"tmf/services/rating/internal/core/domain"
)

// every path of the API: the collection, a record, an unknown path.
var paths = []string{
	handler.ChargePath + "?billingAccount.id=cust-1",
	handler.ChargePath + "/ch-1",
	"/no/such/path",
	"/",
}

func TestEveryPathRefusesARequestWithoutAValidToken(t *testing.T) {
	good := operatorToken()
	for _, tok := range []string{"", "forged", apiauthtest.Tamper(good)} {
		for _, p := range paths {
			svc := newSvc()
			rec := getAs(serve(svc), tok, p)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "%q %s", tok, p)
			assert.Zero(t, svc.calls, "the use case was never called")
		}
	}
}

func TestATokenWithoutTheScopeIsForbiddenBeforeTheRequestIsLookedAt(t *testing.T) {
	for name, tok := range map[string]string{
		"no scope":                   customerToken("cust-1"),
		"unrelated scope":            customerToken("cust-1", "order:read"),
		"own read, no customer":      token("someone", handler.ScopeChargeRead),
		"operator of something else": token("op", "bill:read:any"),
	} {
		for _, p := range paths[:2] {
			// An invalid limit and an empty filter must not matter: the scope is checked first.
			if p == paths[0] {
				p += "&limit=zzz&billingAccount.id="
			}
			svc := newSvc()
			rec := getAs(serve(svc), tok, p)
			require.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", name, p)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), "insufficient_scope")
			assert.Zero(t, svc.calls, "the use case was never called")
		}
	}
}

func TestACustomerReadsItsOwnChargesOnly(t *testing.T) {
	own := customerToken("cust-1", handler.ScopeChargeRead)

	// Without the filter it reads its own account; naming it is the same.
	for _, q := range []string{"", "?billingAccount.id=cust-1"} {
		svc := newSvc()
		rec := getAs(serve(svc), own, handler.ChargePath+q)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, "cust-1", svc.gotCustomer)
	}

	// Another customer's account is refused whether or not it has charges, and so is an empty value.
	svc := newSvc()
	rec := getAs(serve(svc), own, handler.ChargePath+"?billingAccount.id=cust-2")
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `scope="charge:read:any"`)
	rec = getAs(serve(svc), own, handler.ChargePath+"?billingAccount.id=")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Zero(t, svc.calls)

	// A charge by id: its own is served, another account's is the 404 of an unknown id.
	assert.Equal(t, http.StatusOK, getAs(serve(newSvc()), own, handler.ChargePath+"/ch-1").Code)
	foreign := getAs(serve(newSvc()), customerToken("cust-2", handler.ScopeChargeRead), handler.ChargePath+"/ch-1")
	missing := newSvc()
	missing.err = domain.ErrNotFound
	unknown := getAs(serve(missing), customerToken("cust-2", handler.ScopeChargeRead), handler.ChargePath+"/ch-1")
	assert.Equal(t, http.StatusNotFound, foreign.Code)
	assert.Equal(t, unknown.Body.String(), foreign.Body.String(), "a foreign charge looks like an unknown one")
}

func TestAnOperatorReadsAnyAccountAndMustNameOne(t *testing.T) {
	op := token("op", handler.ScopeChargeReadAny)
	svc := newSvc()
	for _, p := range paths[:2] {
		assert.Equal(t, http.StatusOK, getAs(serve(svc), op, p).Code, p)
	}
	assert.Equal(t, "cust-1", svc.gotCustomer)

	// The operator's list filter is passed through as is, the use case refuses a missing one.
	svc = newSvc()
	svc.err = domain.ErrInvalidRequest
	assert.Equal(t, http.StatusBadRequest, getAs(serve(svc), op, handler.ChargePath).Code)
	assert.Equal(t, "", svc.gotCustomer)

	// The plain read scope with the :any scope held too is an operator: it reads a foreign account.
	both := customerToken("cust-1", handler.ScopeChargeRead, handler.ScopeChargeReadAny)
	svc = newSvc()
	assert.Equal(t, http.StatusOK, getAs(serve(svc), both, handler.ChargePath+"?billingAccount.id=cust-9").Code)
	assert.Equal(t, "cust-9", svc.gotCustomer)
	assert.Equal(t, http.StatusOK, getAs(serve(newSvc()), both, handler.ChargePath+"/ch-1").Code)
}

func TestAnUnknownPathBehindAValidTokenIsAJSON404(t *testing.T) {
	rec := get(serve(newSvc()), "/no/such/path")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
}
