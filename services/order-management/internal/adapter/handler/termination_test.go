package handler_test

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/order-management/internal/adapter/handler"
	"tmf/services/order-management/internal/core/domain"
)

const deleteBody = `{"productOrderItem":[{"id":"1","action":"delete","product":{"id":"p-1"}},{"action":"delete","product":{"id":"p-2"}}],"note":[{"text":"moving out"}]}`

func terminationOf(customer string) *fakeUC {
	return &fakeUC{created: domain.ProductOrder{
		ID: "t1", CustomerID: customer, State: domain.StateCompleted, Kind: domain.KindTermination,
		Cart: []byte(`{"items":[{"id":"1","action":"delete","product":{"id":"p-1"}}]}`),
	}}
}

func TestCreate_ACustomerEndsItsOwnProducts(t *testing.T) {
	uc := terminationOf("cust-1")
	resp, body := post(t, rest(uc), handler.BasePath, deleteBody, bearer(tokCustomer))

	require.Equal(t, http.StatusCreated, resp.StatusCode, body)
	assert.Equal(t, handler.BasePath+"/t1", resp.Header.Get("Location"))
	assert.Contains(t, body, `"id":"t1"`)
	assert.Contains(t, body, `"action":"delete"`)
	assert.Equal(t, []domain.TerminationRequest{{OwnerID: "cust-1", ProductIDs: []string{"p-1", "p-2"}, Note: "moving out"}}, uc.terminate)
}

func TestCreate_AnOperatorEndsAnyCustomersProducts(t *testing.T) {
	uc := terminationOf("cust-9")
	resp, _ := post(t, rest(uc), handler.BasePath, `{"productOrderItem":[{"action":"delete","product":{"id":"p-1"}}]}`, bearer(tokOperator))

	assert.Equal(t, http.StatusCreated, resp.StatusCode)
	assert.Equal(t, []domain.TerminationRequest{{ProductIDs: []string{"p-1"}}}, uc.terminate, "no owner limit for an operator")
}

func TestCreate_Is403WithoutTheScopeOrACustomerAnd401WithoutAToken(t *testing.T) {
	auth := fakeAuth{
		"read-only":   {Subject: "u", CustomerID: "cust-1", Scopes: []string{handler.ScopeRead}},
		"no-customer": {Subject: "u", Scopes: []string{handler.ScopeCreate}},
	}
	uc := terminationOf("cust-1")
	h := handler.NewRestHandler(uc, auth).Handler()
	for token := range auth {
		resp, body := post(t, h, handler.BasePath, deleteBody, bearer(token))
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, token)
		assert.Contains(t, body, "forbidden")
		assert.Contains(t, resp.Header.Get("WWW-Authenticate"), `scope="`+handler.ScopeCreate+`"`)
	}
	resp, _ := post(t, h, handler.BasePath, deleteBody, map[string]string{"Authorization": ""})
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Empty(t, uc.terminate, "the use case was never reached")
}

func TestCreate_RefusesWhatIsNotATermination(t *testing.T) {
	for name, body := range map[string]string{
		"not json":      `{`,
		"an add":        `{"productOrderItem":[{"action":"add","product":{"id":"p-1"}}]}`,
		"no action":     `{"productOrderItem":[{"product":{"id":"p-1"}}]}`,
		"no product":    `{"productOrderItem":[{"action":"delete"}]}`,
		"empty product": `{"productOrderItem":[{"action":"delete","product":{"id":""}}]}`,
	} {
		uc := terminationOf("cust-1")
		resp, _ := post(t, rest(uc), handler.BasePath, body, bearer(tokCustomer))
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, name)
		assert.Empty(t, uc.terminate, name)
	}
}

func TestCreate_MapsTheUseCaseErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrProductNotFound, http.StatusNotFound, "notFound"},
		{domain.ErrNotTerminable, http.StatusConflict, "conflict"},
		{domain.ErrInvalidRequest, http.StatusBadRequest, "badRequest"},
		{domain.ErrTerminationUnavailable, http.StatusNotImplemented, "notImplemented"},
		{domain.ErrProductInventoryUnavailable, http.StatusBadGateway, "badGateway"},
		{errors.New("db down"), http.StatusInternalServerError, "internalError"},
	} {
		uc := terminationOf("cust-1")
		uc.err = tc.err
		resp, body := post(t, rest(uc), handler.BasePath, deleteBody, bearer(tokCustomer))
		assert.Equal(t, tc.status, resp.StatusCode, tc.err)
		assert.Contains(t, body, `"code":"`+tc.code+`"`)
	}
}
