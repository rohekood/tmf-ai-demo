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
	"tmf/services/service-activation/internal/adapter/handler"
	"tmf/services/service-activation/internal/core/domain"
)

// testIssuer is the token issuer the handlers under test trust, started by TestMain.
var (
	testIssuer *apiauthtest.Issuer
	testAuth   apiauth.Authenticator
)

func TestMain(m *testing.M) {
	var stop func()
	testIssuer, stop = apiauthtest.Start()
	var err error
	testAuth, err = apiauth.New(apiauth.Config{IssuerURL: testIssuer.URL, Audience: apiauthtest.Audience})
	if err != nil {
		panic(err)
	}
	code := m.Run()
	stop()
	os.Exit(code)
}

func testIssuerAuth() apiauth.Authenticator { return testAuth }

// token mints a token of sub with the scopes given.
func token(sub string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: sub, Scopes: scopes})
}

var allScopes = []string{handler.ScopeMonitorRead, handler.ScopeServiceTestRead}

func allScopesToken() string { return token("test-operator", allScopes...) }

func authedRequest(path string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+allScopesToken())
	return req
}

// route is one endpoint of the API with the one scope it needs; the bad query makes a request that
// gets past the scope check a 400, so no use case is needed.
type route struct{ path, scope string }

var routes = []route{
	{handler.MonitorPath + "?limit=zzz", handler.ScopeMonitorRead},
	{handler.MonitorPath + "/" + id1, handler.ScopeMonitorRead},
	{handler.ServiceTestPath + "?limit=zzz", handler.ScopeServiceTestRead},
	{handler.ServiceTestPath + "/" + id1, handler.ScopeServiceTestRead},
}

func TestEveryPathRefusesARequestWithoutAValidToken(t *testing.T) {
	good := allScopesToken()
	wrongAudience := testIssuer.Token(apiauthtest.Claims{Sub: "op", Audience: "other", Scopes: allScopes})
	paths := []route{{path: "/no/such/path"}, {path: "/"}, {path: "/tmf-api/nothing"}}
	for _, tok := range []string{"", "forged", good[:len(good)-2] + "xx", wrongAudience} {
		for _, rt := range append(append([]route{}, routes...), paths...) {
			uc := &fakeUC{}
			rec := callAs(serve(uc), tok, rt.path)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "%q %s", tok, rt.path)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), "Bearer")
			assert.Zero(t, uc.limit, "the use case was never called")
		}
	}
}

func TestEachRouteNeedsItsOwnScopeAndChecksItBeforeTheRequestIsRead(t *testing.T) {
	for _, rt := range routes {
		var others []string
		for _, s := range allScopes {
			if s != rt.scope {
				others = append(others, s)
			}
		}
		for name, tok := range map[string]string{"the other scope": token("op", others...), "no scope": token("op"), "a customer scope": token("c", "service:read")} {
			uc := &fakeUC{}
			rec := callAs(serve(uc), tok, rt.path)
			require.Equal(t, http.StatusForbidden, rec.Code, "%s: %s", name, rt.path)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `error="insufficient_scope"`)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `scope="`+rt.scope+`"`)
			assert.Zero(t, uc.limit, "the use case was never called")
		}
		// With the scope the request is read: a bad query or an unknown id is the handler's answer.
		rec := callAs(serve(&fakeUC{getErr: domain.ErrNotFound}), token("op", rt.scope), rt.path)
		assert.Contains(t, []int{http.StatusBadRequest, http.StatusNotFound}, rec.Code, rt.path)
	}
}

func TestAnUnknownPathWithAValidTokenIsTheJSON404(t *testing.T) {
	rec := callAs(serve(&fakeUC{}), token("op"), "/no/such/path")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), `"code":"notFound"`)
}
