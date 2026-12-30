package handler_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth"
	"tmf/pkg/apiauth/apiauthtest"
	"tmf/services/resource-inventory/internal/adapter/handler"
	"tmf/services/resource-inventory/internal/core/domain"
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

// token mints a token of sub with the scopes given; customer is set when non-empty.
func token(sub, customer string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: sub, Customer: customer, Scopes: scopes})
}

// operatorToken holds the scope that reads the inventory: the token do sends.
func operatorToken() string { return token("test-operator", "", handler.ScopeResourceReadAny) }

// serve is the REST handler under test, mounted the way the service mounts it.
func serve(uc *fakeUC) http.Handler {
	authn, err := apiauth.New(testIssuer.Config())
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	handler.NewRestHandler(uc, authn).Register(mux)
	return mux
}

// doAs sends GET target with the bearer token tok (none when empty).
func doAs(h http.Handler, tok, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	h.ServeHTTP(rec, req)
	return rec
}

// the paths of the API: the collection, a record, an unknown path.
var paths = []string{handler.BasePath, handler.BasePath + "/r1", "/no/such/path", "/"}

func TestEveryPathRefusesARequestWithoutAValidToken(t *testing.T) {
	good := operatorToken()
	wrongAudience := testIssuer.Token(apiauthtest.Claims{Sub: "op", Audience: "other", Scopes: []string{handler.ScopeResourceReadAny}})
	for _, tok := range []string{"", "forged", good[:len(good)-2] + "xx", wrongAudience} {
		for _, p := range paths {
			uc := &fakeUC{resource: sample("r1", domain.StateReserved)}
			rec := doAs(serve(uc), tok, p)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "%q %s", tok, p)
			assert.Empty(t, uc.gotID, "the use case was never called")
			assert.Empty(t, uc.limit, "the use case was never called")
		}
	}
}

func TestATokenWithoutTheScopeIsForbiddenBeforeTheRequestIsLookedAt(t *testing.T) {
	for name, tok := range map[string]string{
		"no scope":                   token("someone", ""),
		"unrelated scope":            token("someone", "", "order:read"),
		"a customer's own read":      token("auth0|c1", "c1", "resource:read"),
		"operator of something else": token("op", "", "service:read:any"),
	} {
		for _, p := range []string{
			// An invalid limit and a bad filter must not matter: the scope is checked first.
			handler.BasePath + "?limit=zzz&lifecycleState=bogus&name=",
			handler.BasePath + "/r1",
		} {
			uc := &fakeUC{resource: sample("r1", domain.StateReserved), err: assert.AnError}
			rec := doAs(serve(uc), tok, p)
			require.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", name, p)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `error="insufficient_scope"`)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `scope="resource:read:any"`)
			assert.Empty(t, uc.gotID, "the use case was never called")
			assert.Empty(t, uc.limit, "the use case was never called")
		}
	}
}

func TestAnOperatorReadsTheInventory(t *testing.T) {
	op := token("op", "", handler.ScopeResourceReadAny)
	uc := &fakeUC{resource: sample("r1", domain.StateReserved), list: []domain.Resource{sample("r1", domain.StateReserved)}}
	for _, p := range paths[:2] {
		assert.Equal(t, http.StatusOK, doAs(serve(uc), op, p).Code, p)
	}
	assert.Equal(t, "r1", uc.gotID)
	assert.Equal(t, 100, uc.limit)

	// A customer claim does not narrow the operator: the scope alone decides.
	assert.Equal(t, http.StatusOK, doAs(serve(uc), token("op", "c1", handler.ScopeResourceReadAny), paths[0]).Code)

	// An unknown path with a valid token is the JSON 404, not a 401 or 403.
	rec := doAs(serve(uc), op, "/no/such/path")
	assert.Equal(t, http.StatusNotFound, rec.Code)
}
