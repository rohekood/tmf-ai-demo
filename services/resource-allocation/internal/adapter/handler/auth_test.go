package handler_test

import (
	"net/http"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth/apiauthtest"
	"tmf/pkg/rabbitmq"
	"tmf/services/resource-allocation/internal/adapter/handler"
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

// token mints a token of sub with the scopes given.
func token(sub string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: sub, Scopes: scopes})
}

var allScopes = []string{
	handler.ScopeOrderRead, handler.ScopeOrderCreate, handler.ScopeOrderCancel,
	handler.ScopeCatalogRead, handler.ScopePoolRead, handler.ScopePoolManage,
}

func allScopesToken() string { return token("test-operator", allScopes...) }

// route is one endpoint of the API with the one scope it needs.
type route struct{ method, path, body, scope string }

var routes = []route{
	{http.MethodPost, handler.OrderPath, createBody, handler.ScopeOrderCreate},
	{http.MethodGet, handler.OrderPath + "?limit=zzz", "", handler.ScopeOrderRead},
	{http.MethodGet, handler.OrderPath + "/" + orderID, "", handler.ScopeOrderRead},
	{http.MethodPost, handler.CancelPath, `{"resourceOrder":{"id":"x"}}`, handler.ScopeOrderCancel},
	{http.MethodGet, handler.SpecificationPath, "", handler.ScopeCatalogRead},
	{http.MethodGet, handler.SpecificationPath + "/RS_PORT", "", handler.ScopeCatalogRead},
	{http.MethodGet, handler.PoolPath, "", handler.ScopePoolRead},
	{http.MethodGet, handler.PoolPath + "/RS_PORT", "", handler.ScopePoolRead},
	{http.MethodGet, handler.PoolPath + "/RS_PORT/resource?limit=zzz", "", handler.ScopePoolRead},
	{http.MethodPost, handler.PoolPath + "/RS_PORT/resource", `not json`, handler.ScopePoolManage},
	{http.MethodPost, handler.PoolPath + "/RS_PORT/resource/" + resourceID + "/retire", "", handler.ScopePoolManage},
}

func TestEveryPathRefusesARequestWithoutAValidToken(t *testing.T) {
	good := allScopesToken()
	wrongAudience := testIssuer.Token(apiauthtest.Claims{Sub: "op", Audience: "other", Scopes: allScopes})
	paths := []route{{http.MethodGet, "/no/such/path", "", ""}, {http.MethodGet, "/", "", ""}, {http.MethodPost, "/healthz", "", ""}}
	for _, tok := range []string{"", "forged", good[:len(good)-2] + "xx", wrongAudience} {
		for _, rt := range append(append([]route{}, routes...), paths...) {
			svc := &fakeSvc{}
			rec := callAs(serve(svc), tok, rt.method, rt.path, rt.body)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "%q %s %s", tok, rt.method, rt.path)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), "Bearer")
			assert.Empty(t, svc.calls, "the use case was never called")
		}
	}
}

func TestEachRouteNeedsItsOwnScopeAndChecksItBeforeTheRequestIsRead(t *testing.T) {
	for _, rt := range routes {
		// A token with every scope but this route's, and one with no scope at all.
		var others []string
		for _, s := range allScopes {
			if s != rt.scope {
				others = append(others, s)
			}
		}
		for name, tok := range map[string]string{"all other scopes": token("op", others...), "no scope": token("op"), "a customer scope": token("c", "order:read")} {
			svc := &fakeSvc{}
			rec := callAs(serve(svc), tok, rt.method, rt.path, rt.body)
			require.Equal(t, http.StatusForbidden, rec.Code, "%s: %s %s", name, rt.method, rt.path)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `error="insufficient_scope"`)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `scope="`+rt.scope+`"`)
			assert.Empty(t, svc.calls, "the use case was never called")
		}
		// With the scope the request is read: a bad query or body is the handler's 400, not a 403.
		rec := callAs(serve(&fakeSvc{}), token("op", rt.scope), rt.method, rt.path, rt.body)
		assert.NotEqual(t, http.StatusForbidden, rec.Code, "%s %s", rt.method, rt.path)
		assert.NotEqual(t, http.StatusUnauthorized, rec.Code, "%s %s", rt.method, rt.path)
	}
}

func TestAnUnknownPathWithAValidTokenIsTheJSON404(t *testing.T) {
	rec := callAs(serve(&fakeSvc{}), token("op"), http.MethodGet, "/no/such/path", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), `"code":"notFound"`)
}

func TestTheAuditUserIsTheTokenSubjectNeverAHeader(t *testing.T) {
	svc := &fakeSvc{created: true, order: completedOrder()}
	rec := callAsHeader(serve(svc), token("auth0|operator-7", handler.ScopePoolManage), http.MethodPost, handler.PoolPath+"/RS_PORT/resource", `{"name":"P1"}`, rabbitmq.HeaderUserID, "mallory")
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "auth0|operator-7", svc.user)

	svc = &fakeSvc{created: true, order: completedOrder()}
	rec = callAsHeader(serve(svc), token("fulfilment-svc", handler.ScopeOrderCreate), http.MethodPost, handler.OrderPath, createBody, rabbitmq.HeaderUserID, "mallory")
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "fulfilment-svc", svc.user)

	// A token without a subject leaves no audit user, whatever the header says.
	svc = &fakeSvc{created: true, order: completedOrder()}
	noSub := testIssuer.Token(apiauthtest.Claims{Scopes: []string{handler.ScopeOrderCreate}})
	callAsHeader(serve(svc), noSub, http.MethodPost, handler.OrderPath, createBody, rabbitmq.HeaderUserID, "mallory")
	assert.Empty(t, svc.user)
}
