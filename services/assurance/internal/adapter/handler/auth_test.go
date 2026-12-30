package handler_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/pkg/apiauth/apiauthtest"
	"tmf/services/assurance/internal/adapter/handler"
)

type route struct{ method, path, body string }

// every route of the API, with a body valid enough to pass validation if the auth check let it through.
var routes = []route{
	{http.MethodPost, handler.TicketPath, `{"name":"x"}`},
	{http.MethodGet, handler.TicketPath, ""},
	{http.MethodGet, handler.TicketPath + "/" + ticketID, ""},
	{http.MethodPatch, handler.TicketPath + "/" + ticketID, `{"status":"inProgress"}`},
	{http.MethodGet, "/no/such/path", ""},
	{http.MethodDelete, handler.TicketPath + "/" + ticketID, ""},
}

func TestEveryRouteRefusesARequestWithoutAValidToken(t *testing.T) {
	forged := token("op", handler.ScopeRead, handler.ScopeCreate, handler.ScopeUpdate)
	for _, tok := range []string{"", "forged", "operator", apiauthtest.Tamper(forged)} {
		for _, r := range routes {
			svc := &fakeSvc{ticket: sampleTicket()}
			rec := callAs(serve(svc), tok, r.method, r.path, r.body)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "%q %s %s", tok, r.method, r.path)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), "Bearer")
			assert.Zero(t, svc.opened, "the service was never called")
			assert.Empty(t, svc.gotID)
			assert.Empty(t, svc.gotTrans.ID)
		}
	}
	// A non-bearer scheme is no token either.
	req := httptest.NewRequest(http.MethodGet, handler.TicketPath, nil)
	req.Header.Set("Authorization", "Basic b3BlcmF0b3I6eA==")
	rec := httptest.NewRecorder()
	serve(&fakeSvc{}).ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestAnAuthenticatedCallerWithoutTheScopeIsForbidden(t *testing.T) {
	// Who may call which route: the operator all of them, the others what their one scope names.
	ticketRoutes := routes[:4]
	for scope, allowedRoute := range map[string]func(r route) bool{
		"":                  func(route) bool { return false },
		"unrelated:read":    func(route) bool { return false },
		"ticket:read":       func(route) bool { return false }, // a customer-style scope grants nothing here
		handler.ScopeRead:   func(r route) bool { return r.method == http.MethodGet },
		handler.ScopeCreate: func(r route) bool { return r.method == http.MethodPost },
		handler.ScopeUpdate: func(r route) bool { return r.method == http.MethodPatch },
	} {
		for _, r := range ticketRoutes {
			svc := &fakeSvc{ticket: sampleTicket()}
			var scopes []string
			if scope != "" {
				scopes = []string{scope}
			}
			rec := callAs(serve(svc), token("someone", scopes...), r.method, r.path, r.body)
			if allowedRoute(r) {
				assert.Less(t, rec.Code, 300, "%q %s %s", scope, r.method, r.path)
				continue
			}
			assert.Equal(t, http.StatusForbidden, rec.Code, "%q %s %s", scope, r.method, r.path)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `error="insufficient_scope"`)
			assert.Contains(t, rec.Body.String(), `"code":"forbidden"`)
			assert.Zero(t, svc.opened)
			assert.Empty(t, svc.gotID)
			assert.Empty(t, svc.gotTrans.ID)
			assert.Empty(t, svc.gotFilter.Limit)
		}
	}
}

func TestTheScopeIsCheckedBeforeTheRequestIsLookedAt(t *testing.T) {
	// A caller without the scope learns nothing about ids or bodies: 403, not 404 or 400.
	for _, r := range []route{
		{http.MethodPatch, handler.TicketPath + "/nope", `{`},
		{http.MethodGet, handler.TicketPath + "/nope", ""},
		{http.MethodPost, handler.TicketPath, `{`},
		{http.MethodGet, handler.TicketPath + "?limit=0", ""},
	} {
		rec := callAs(serve(&fakeSvc{}), token("someone", "unrelated:read"), r.method, r.path, r.body)
		assert.Equal(t, http.StatusForbidden, rec.Code, "%s %s", r.method, r.path)
	}
}

func TestUnknownMethodsAndPathsAreRefusedWithoutAToken(t *testing.T) {
	// The catch-all is behind the token check too: an unknown path is 401, not a 404 that maps the API.
	rec := callAs(serve(&fakeSvc{}), "", http.MethodGet, "/anything", "")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	// With a token it is the JSON 404.
	rec = callAs(serve(&fakeSvc{}), token("someone"), http.MethodGet, "/anything", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
}
