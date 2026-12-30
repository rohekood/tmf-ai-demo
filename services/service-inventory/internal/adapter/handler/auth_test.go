package handler_test

import (
	"net/http"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth"
	"tmf/pkg/apiauth/apiauthtest"
	"tmf/services/service-inventory/internal/adapter/handler"
	"tmf/services/service-inventory/internal/core/domain"
)

// testIssuer is the token issuer the handlers under test trust, started by TestMain.
var testIssuer *apiauthtest.Issuer

func TestMain(m *testing.M) {
	var stop func()
	testIssuer, stop = apiauthtest.Start()
	code := m.Run()
	stop()
	os.Exit(code)
}

// token mints a token for a caller without a customer.
func token(sub string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: sub, Scopes: scopes})
}

// customerToken mints the token of customer: the customer claim and the given scopes.
func customerToken(customer string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: "auth0|" + customer, Scopes: scopes, Customer: customer})
}

// operatorToken holds the scope that reads every customer's services: the token get sends.
func operatorToken() string { return token("test-operator", handler.ScopeServiceReadAny) }

// serve is the REST handler under test, with the same mux layout the service mounts.
func serve(uc *fakeUC) http.Handler {
	authn, err := apiauth.New(testIssuer.Config())
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	handler.NewRestHandler(uc, authn).Register(mux)
	return mux
}

// the paths of the API: the collection, a record, an unknown path.
var paths = []string{
	handler.BasePath + "?relatedParty.id=cust-1",
	handler.BasePath + "/s1",
	"/no/such/path",
	"/",
}

func ownedService() *fakeUC {
	return &fakeUC{service: domain.Service{ID: "s1", CustomerID: "cust-1", State: "active"}, list: []domain.Service{{ID: "s1", CustomerID: "cust-1"}}}
}

func TestEveryPathRefusesARequestWithoutAValidToken(t *testing.T) {
	good := operatorToken()
	for _, tok := range []string{"", "forged", good[:len(good)-2] + "xx"} {
		for _, p := range paths {
			uc := ownedService()
			resp, _ := getAs(t, serve(uc), tok, p)
			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "%q %s", tok, p)
			assert.Empty(t, uc.filter, "the use case was never called")
		}
	}
}

func TestATokenWithoutTheScopeIsForbiddenBeforeTheRequestIsLookedAt(t *testing.T) {
	for name, tok := range map[string]string{
		"no scope":                   customerToken("cust-1"),
		"unrelated scope":            customerToken("cust-1", "order:read"),
		"own read, no customer":      token("someone", handler.ScopeServiceRead),
		"operator of something else": token("op", "charge:read:any"),
	} {
		for _, p := range paths[:2] {
			// An invalid limit and an empty filter must not matter: the scope is checked first.
			if p == paths[0] {
				p += "&limit=zzz&relatedParty.id=&state=bogus"
			}
			uc := ownedService()
			uc.err = assert.AnError
			resp, _ := getAs(t, serve(uc), tok, p)
			require.Equal(t, http.StatusForbidden, resp.StatusCode, "%s: %s", name, p)
			assert.Contains(t, resp.Header.Get("WWW-Authenticate"), "insufficient_scope")
			assert.Equal(t, domain.Filter{}, uc.filter, "the use case was never called")
		}
	}
}

func TestACustomerReadsItsOwnServicesOnly(t *testing.T) {
	own := customerToken("cust-1", handler.ScopeServiceRead)

	// Without the filter it reads its own; naming itself is the same; the state filter composes.
	for _, q := range []string{"", "?relatedParty.id=cust-1", "?state=active"} {
		uc := ownedService()
		resp, body := getAs(t, serve(uc), own, handler.BasePath+q)
		require.Equal(t, http.StatusOK, resp.StatusCode, body)
		assert.Equal(t, "cust-1", uc.filter.CustomerID, q)
	}

	// Another customer is refused whether or not it has services; an empty value is a 400.
	uc := ownedService()
	resp, _ := getAs(t, serve(uc), own, handler.BasePath+"?relatedParty.id=cust-2")
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Contains(t, resp.Header.Get("WWW-Authenticate"), `scope="service:read:any"`)
	resp, _ = getAs(t, serve(uc), own, handler.BasePath+"?relatedParty.id=")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Equal(t, domain.Filter{}, uc.filter, "nothing was listed")

	// A service by id: its own is served, another customer's is the 404 of an unknown id.
	resp, _ = getAs(t, serve(ownedService()), own, handler.BasePath+"/s1")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	resp, foreign := getAs(t, serve(ownedService()), customerToken("cust-2", handler.ScopeServiceRead), handler.BasePath+"/s1")
	missing := &fakeUC{err: domain.ErrNotFound}
	_, unknown := getAs(t, serve(missing), customerToken("cust-2", handler.ScopeServiceRead), handler.BasePath+"/s1")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Equal(t, unknown, foreign, "a foreign service looks like an unknown one")

	// A service without a customer belongs to no customer.
	noOwner := &fakeUC{service: domain.Service{ID: "s1"}}
	resp, _ = getAs(t, serve(noOwner), own, handler.BasePath+"/s1")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestAnOperatorReadsAnyCustomersServices(t *testing.T) {
	op := token("op", handler.ScopeServiceReadAny)
	uc := ownedService()
	for _, p := range paths[:2] {
		resp, _ := getAs(t, serve(uc), op, p)
		assert.Equal(t, http.StatusOK, resp.StatusCode, p)
	}
	assert.Equal(t, "cust-1", uc.filter.CustomerID)

	// The filter is optional for an operator; an empty value is still a 400.
	uc = ownedService()
	resp, _ := getAs(t, serve(uc), op, handler.BasePath)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, domain.Filter{}, uc.filter)
	resp, _ = getAs(t, serve(uc), op, handler.BasePath+"?relatedParty.id=")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	// The plain read scope with the :any scope held too is an operator.
	both := customerToken("cust-2", handler.ScopeServiceRead, handler.ScopeServiceReadAny)
	resp, _ = getAs(t, serve(ownedService()), both, handler.BasePath+"?relatedParty.id=cust-1")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	resp, _ = getAs(t, serve(ownedService()), both, handler.BasePath+"/s1")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}
