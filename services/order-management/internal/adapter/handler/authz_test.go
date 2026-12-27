package handler_test

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/adapter/handler"
	"tmf/services/order-management/internal/core/domain"
)

const cancelBody = `{"productOrder":{"id":"o1"},"cancellationReason":"moved"}`

func ownedBy(customer string) *fakeUC {
	return &fakeUC{order: domain.ProductOrder{ID: "o1", CustomerID: customer, State: domain.StateCompleted, Cart: []byte(`{}`)}}
}

func TestRestAuth_NoValidTokenIs401OnEveryRoute(t *testing.T) {
	uc := ownedBy("cust-1")
	h := rest(uc)
	for _, token := range []string{"", "forged"} {
		for name, call := range map[string]func() *http.Response{
			"get":     func() *http.Response { r, _ := getAs(t, h, handler.BasePath+"/o1", token); return r },
			"list":    func() *http.Response { r, _ := getAs(t, h, handler.BasePath, token); return r },
			"unknown": func() *http.Response { r, _ := getAs(t, h, "/tmf-api/nope", token); return r },
			"cancel": func() *http.Response {
				// post sends the operator token unless Authorization is given; "" is no token.
				hdr := map[string]string{"Authorization": ""}
				if token != "" {
					hdr["Authorization"] = "Bearer " + token
				}
				r, _ := post(t, h, handler.CancelPath, cancelBody, hdr)
				return r
			},
		} {
			resp := call()
			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "%s with token %q", name, token)
			assert.Contains(t, resp.Header.Get("WWW-Authenticate"), "Bearer")
		}
	}
	assert.Empty(t, uc.requests, "nothing was cancelled")
}

func TestRestAuth_NoUseCaseCallBeforeAuthentication(t *testing.T) {
	// The use case would answer 500 for every call; a 401 proves it was never reached.
	h := rest(&fakeUC{err: errors.New("must not be called"), listErr: errors.New("must not be called")})
	resp, _ := getAs(t, h, handler.BasePath+"/o1", "")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestRestAuth_OperatorReadsAndListsAnyOrder(t *testing.T) {
	h := rest(ownedBy("cust-9"))
	resp, _ := getAs(t, h, handler.BasePath+"/o1", tokOperator)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	resp, _ = getAs(t, h, handler.BasePath, tokOperator)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestRestAuth_CustomerReadsItsOwnOrder(t *testing.T) {
	resp, body := getAs(t, rest(ownedBy("cust-1")), handler.BasePath+"/o1", tokCustomer)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, `"id":"o1"`)
}

func TestRestAuth_AnotherCustomersOrderLooksLikeAnUnknownOne(t *testing.T) {
	foreign, _ := getAs(t, rest(ownedBy("cust-1")), handler.BasePath+"/o1", tokOther)
	foreignBody := bodyOf(t, rest(ownedBy("cust-1")), handler.BasePath+"/o1", tokOther)
	unknownBody := bodyOf(t, rest(&fakeUC{err: domain.ErrNotFound}), handler.BasePath+"/o1", tokOther)
	assert.Equal(t, http.StatusNotFound, foreign.StatusCode)
	assert.Equal(t, unknownBody, foreignBody, "a foreign order and an unknown id answer identically")

	// An order with no customer is nobody's.
	resp, _ := getAs(t, rest(ownedBy("")), handler.BasePath+"/o1", tokCustomer)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func bodyOf(t *testing.T, h http.Handler, path, token string) string {
	t.Helper()
	_, body := getAs(t, h, path, token)
	return body
}

func TestRestAuth_ReadIs403WithoutTheScopeOrACustomer(t *testing.T) {
	auth := fakeAuth{
		"no-scope":    {Subject: "u", CustomerID: "cust-1"},
		"cancel-only": {Subject: "u", CustomerID: "cust-1", Scopes: []string{handler.ScopeCancel, handler.ScopeCancelAny}},
		"no-customer": {Subject: "u", Scopes: []string{handler.ScopeRead}},
	}
	uc := ownedBy("cust-1")
	h := handler.NewRestHandler(uc, auth).Handler()
	for token := range auth {
		resp, body := getAs(t, h, handler.BasePath+"/o1", token)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, token)
		assert.Contains(t, body, `"code":"forbidden"`)
		assert.Contains(t, resp.Header.Get("WWW-Authenticate"), `error="insufficient_scope"`)
		assert.Contains(t, resp.Header.Get("WWW-Authenticate"), `scope="`+handler.ScopeRead+`"`)
	}
}

func TestRestAuth_ListIsOperatorOnly(t *testing.T) {
	resp, body := getAs(t, rest(&fakeUC{orders: []domain.ProductOrder{{ID: "a", Cart: []byte(`{}`)}}}), handler.BasePath, tokCustomer)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.NotContains(t, body, `"id":"a"`)
	assert.Contains(t, resp.Header.Get("WWW-Authenticate"), `scope="`+handler.ScopeReadAny+`"`)
}

func TestRestAuth_OperatorCancelsAnyOrder(t *testing.T) {
	uc := ownedBy("cust-9")
	resp, _ := post(t, rest(uc), handler.CancelPath, cancelBody, bearer(tokOperator))
	assert.Equal(t, http.StatusCreated, resp.StatusCode)
	assert.Equal(t, []domain.CancelRequest{{OrderID: "o1", Reason: "moved"}}, uc.requests)
}

func TestRestAuth_CustomerCancelsItsOwnOrder(t *testing.T) {
	uc := ownedBy("cust-1")
	resp, _ := post(t, rest(uc), handler.CancelPath, cancelBody, bearer(tokCustomer))
	assert.Equal(t, http.StatusCreated, resp.StatusCode)
	assert.Equal(t, []domain.CancelRequest{{OrderID: "o1", Reason: "moved"}}, uc.requests)
	assert.Equal(t, "auth0|u1", uc.requested[0].Value(rabbitmq.ContextKeyUserID), "the audit user is the customer's subject")
}

func TestRestAuth_CustomerCannotCancelAnotherCustomersOrder(t *testing.T) {
	uc := ownedBy("cust-1")
	resp, body := post(t, rest(uc), handler.CancelPath, cancelBody, bearer(tokOther))
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.JSONEq(t, `{"code":"notFound","reason":"order not found"}`, body)
	assert.Empty(t, uc.requests, "the cancel never reaches the use case")

	unknown := &fakeUC{err: domain.ErrNotFound}
	resp, body2 := post(t, rest(unknown), handler.CancelPath, cancelBody, bearer(tokOther))
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Equal(t, body, body2, "a foreign order and an unknown id answer identically")
}

func TestRestAuth_CustomerCancelOwnershipLookupFailureIsReported(t *testing.T) {
	uc := &fakeUC{err: errors.New("db down")}
	resp, body := post(t, rest(uc), handler.CancelPath, cancelBody, bearer(tokCustomer))
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.NotContains(t, body, "db down")
	assert.Empty(t, uc.requests)
}

func TestRestAuth_CancelIs403WithoutTheScopeOrACustomer(t *testing.T) {
	auth := fakeAuth{
		"read-only":   {Subject: "u", CustomerID: "cust-1", Scopes: []string{handler.ScopeRead, handler.ScopeReadAny}},
		"no-customer": {Subject: "u", Scopes: []string{handler.ScopeCancel}},
		"nothing":     {Subject: "u"},
	}
	uc := ownedBy("cust-1")
	h := handler.NewRestHandler(uc, auth).Handler()
	for token := range auth {
		resp, body := post(t, h, handler.CancelPath, cancelBody, bearer(token))
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, token)
		assert.Contains(t, body, `"code":"forbidden"`)
		assert.Contains(t, resp.Header.Get("WWW-Authenticate"), `scope="`+handler.ScopeCancel+`"`)
	}
	assert.Empty(t, uc.requests)
}

func TestRestAuth_ScopeIsCheckedBeforeTheBodyIsRead(t *testing.T) {
	resp, _ := post(t, rest(&fakeUC{}), handler.CancelPath, `nope`, bearer(tokOther+"-x"))
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	h := handler.NewRestHandler(&fakeUC{}, fakeAuth{"t": {Subject: "u"}}).Handler()
	resp, _ = post(t, h, handler.CancelPath, `nope`, bearer("t"))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "a caller without the scope learns nothing from a 400")
}

func TestRestAuth_CustomerBadBodyIs400(t *testing.T) {
	uc := ownedBy("cust-1")
	resp, _ := post(t, rest(uc), handler.CancelPath, `{}`, bearer(tokCustomer))
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}
