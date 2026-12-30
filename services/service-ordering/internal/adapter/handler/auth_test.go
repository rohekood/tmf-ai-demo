package handler_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/pkg/apiauth/apiauthtest"
	"tmf/pkg/rabbitmq"
	"tmf/services/service-ordering/internal/adapter/handler"
)

type route struct{ method, path, body string }

// every route of the API, with a body valid enough to pass validation if the auth check let it through.
var routes = []route{
	{http.MethodPost, handler.OrderPath, createBody},
	{http.MethodGet, handler.OrderPath, ""},
	{http.MethodGet, handler.OrderPath + "/" + orderID, ""},
	{http.MethodPatch, handler.OrderPath + "/" + orderID, `{"state":"inProgress"}`},
	{http.MethodPost, handler.CancelPath, `{"serviceOrder":{"id":"` + orderID + `"}}`},
	{http.MethodGet, "/no/such/path", ""},
	{http.MethodDelete, handler.OrderPath + "/" + orderID, ""},
}

func TestEveryRouteRefusesARequestWithoutAValidToken(t *testing.T) {
	forged := token("op", handler.ScopeRead, handler.ScopeCreate, handler.ScopeUpdate, handler.ScopeCancel)
	for _, tok := range []string{"", "forged", "operator", apiauthtest.Tamper(forged)} {
		for _, r := range routes {
			svc := &fakeSvc{order: inProgressOrder()}
			rec := callAs(serve(svc), tok, r.method, r.path, r.body)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "%q %s %s", tok, r.method, r.path)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), "Bearer")
			assert.Zero(t, svc.calls, "the service was never called")
		}
	}
	// A non-bearer scheme is no token either.
	req := httptest.NewRequest(http.MethodGet, handler.OrderPath, nil)
	req.Header.Set("Authorization", "Basic b3BlcmF0b3I6eA==")
	rec := httptest.NewRecorder()
	serve(&fakeSvc{}).ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

func TestAnAuthenticatedCallerWithoutTheScopeIsForbidden(t *testing.T) {
	// Who may call which route: the operator all of them, the others what their one scope names.
	apiRoutes := routes[:5]
	for scope, allowed := range map[string]func(r route) bool{
		"":                  func(route) bool { return false },
		"unrelated:read":    func(route) bool { return false },
		"serviceorder:read": func(route) bool { return false }, // a customer-style scope grants nothing here
		handler.ScopeRead:   func(r route) bool { return r.method == http.MethodGet },
		handler.ScopeCreate: func(r route) bool { return r.method == http.MethodPost && r.path == handler.OrderPath },
		handler.ScopeUpdate: func(r route) bool { return r.method == http.MethodPatch },
		handler.ScopeCancel: func(r route) bool { return r.path == handler.CancelPath },
	} {
		for _, r := range apiRoutes {
			svc := &fakeSvc{order: inProgressOrder()}
			var scopes []string
			if scope != "" {
				scopes = []string{scope}
			}
			rec := callAs(serve(svc), token("someone", scopes...), r.method, r.path, r.body)
			if allowed(r) {
				assert.Less(t, rec.Code, 300, "%q %s %s", scope, r.method, r.path)
				continue
			}
			assert.Equal(t, http.StatusForbidden, rec.Code, "%q %s %s", scope, r.method, r.path)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `error="insufficient_scope"`)
			assert.Contains(t, rec.Body.String(), `"code":"forbidden"`)
			assert.Zero(t, svc.calls)
		}
	}
}

func TestTheScopeIsCheckedBeforeTheRequestIsLookedAt(t *testing.T) {
	// A caller without the scope learns nothing about ids or bodies: 403, not 404 or 400.
	for _, r := range []route{
		{http.MethodPatch, handler.OrderPath + "/nope", `{`},
		{http.MethodGet, handler.OrderPath + "/nope", ""},
		{http.MethodPost, handler.OrderPath, `{`},
		{http.MethodPost, handler.CancelPath, `{`},
		{http.MethodGet, handler.OrderPath + "?limit=0", ""},
	} {
		svc := &fakeSvc{}
		rec := callAs(serve(svc), token("someone", "unrelated:read"), r.method, r.path, r.body)
		assert.Equal(t, http.StatusForbidden, rec.Code, "%s %s", r.method, r.path)
		assert.Zero(t, svc.calls)
	}
}

func TestUnknownPathsAreRefusedWithoutAToken(t *testing.T) {
	// The catch-all is behind the token check too: an unknown path is 401, not a 404 that maps the API.
	rec := callAs(serve(&fakeSvc{}), "", http.MethodGet, "/anything", "")
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
	// With a token it is the JSON 404.
	rec = callAs(serve(&fakeSvc{}), token("someone"), http.MethodGet, "/anything", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestTheAuditUserIsTheTokenSubject(t *testing.T) {
	svc := &fakeSvc{order: inProgressOrder(), created: true}
	h := serve(svc)

	rec := callAs(h, token("auth0|op-7", handler.ScopeCreate), http.MethodPost, handler.OrderPath, createBody)
	assert.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "auth0|op-7", svc.gotUser)

	// X-User-ID names nobody: the subject (the client id of a service) stays the audit user, for a PATCH and a cancel alike.
	for _, r := range []route{
		{http.MethodPatch, handler.OrderPath + "/" + orderID, `{"state":"inProgress"}`},
		{http.MethodPost, handler.CancelPath, `{"serviceOrder":{"id":"` + orderID + `"}}`},
	} {
		svc.gotUser = nil
		req := httptest.NewRequest(r.method, r.path, strings.NewReader(r.body))
		req.Header.Set("Authorization", "Bearer "+token("fulfilment-client", handler.ScopeUpdate, handler.ScopeCancel))
		req.Header.Set(rabbitmq.HeaderUserID, "mallory")
		h.ServeHTTP(httptest.NewRecorder(), req)
		assert.Equal(t, "fulfilment-client", svc.gotUser, r.path)
	}
}

func TestPatchToCancelledNeedsTheCancelScopeToo(t *testing.T) {
	cancelBody := `{"state":"cancelled","cancellationReason":"no longer needed"}`
	path := handler.OrderPath + "/" + orderID

	// An update-only token cannot cancel through PATCH: 403, the service is never called.
	svc := &fakeSvc{order: inProgressOrder()}
	rec := callAs(serve(svc), token("fulfilment", handler.ScopeUpdate), http.MethodPatch, path, cancelBody)
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `error="insufficient_scope"`)
	assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `scope="`+handler.ScopeCancel+`"`)
	assert.Contains(t, rec.Body.String(), `"code":"forbidden"`)
	assert.Zero(t, svc.calls, "the order is unchanged")

	// Update plus cancel may.
	svc = &fakeSvc{order: inProgressOrder()}
	rec = callAs(serve(svc), token("op", handler.ScopeUpdate, handler.ScopeCancel), http.MethodPatch, path, cancelBody)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "cancelled", svc.gotTransition.To)

	// Any other move needs update only.
	svc = &fakeSvc{order: inProgressOrder()}
	rec = callAs(serve(svc), token("fulfilment", handler.ScopeUpdate), http.MethodPatch, path, `{"state":"inProgress"}`)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, 1, svc.calls)
}

func TestAnIdempotentRepeatOfACreateIsReadableOnlyWithTheReadScope(t *testing.T) {
	// created is false: the external id has an order already.
	svc := &fakeSvc{order: inProgressOrder()}
	h := serve(svc)

	rec := callAs(h, token("fulfilment", handler.ScopeCreate), http.MethodPost, handler.OrderPath, createBody)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"id":"`+orderID+`","href":"`+handler.OrderPath+`/`+orderID+`","state":"inProgress","externalId":"po-1"}`, rec.Body.String())

	rec = callAs(h, token("op", handler.ScopeCreate, handler.ScopeRead), http.MethodPost, handler.OrderPath, createBody)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"serviceOrderItem"`)
	assert.Contains(t, rec.Body.String(), `"customerId":"cust-1"`)

	// A new order is the acknowledgement for everyone, as before.
	svc.created = true
	rec = callAs(h, token("fulfilment", handler.ScopeCreate), http.MethodPost, handler.OrderPath, createBody)
	assert.Equal(t, http.StatusCreated, rec.Code)
	assert.Contains(t, rec.Body.String(), `"serviceOrderItem"`)
}
