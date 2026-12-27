package handler_test

import (
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/services/product-inventory/internal/adapter/handler"
	"tmf/services/product-inventory/internal/core/domain"
)

func ownedBy(customer string) *fakeUC {
	return &fakeUC{
		product:  domain.Product{ID: "p1", CustomerID: customer, Status: domain.StatusCreated},
		products: []domain.Product{{ID: "p1", CustomerID: customer, Status: domain.StatusCreated}},
		total:    1,
	}
}

func TestRestAuth_NoValidTokenIs401OnEveryRoute(t *testing.T) {
	h := rest(ownedBy("cust-1"))
	for _, token := range []string{"", "forged"} {
		for name, path := range map[string]string{
			"get": handler.BasePath + "/p1", "list": handler.BasePath, "unknown": "/tmf-api/nope",
		} {
			resp, body := getAs(t, h, path, token)
			assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "%s with token %q", name, token)
			assert.Contains(t, resp.Header.Get("WWW-Authenticate"), "Bearer")
			assert.NotContains(t, body, "p1")
		}
	}
}

func TestRestAuth_NoUseCaseCallBeforeAuthentication(t *testing.T) {
	// The use case would answer 500 for every call; a 401 proves it was never reached.
	h := rest(&fakeUC{err: errors.New("must not be called"), listErr: errors.New("must not be called")})
	for _, path := range []string{handler.BasePath + "/p1", handler.BasePath} {
		resp, _ := getAs(t, h, path, "")
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	}
}

func TestRestAuth_OperatorReadsAndListsAnyCustomersProducts(t *testing.T) {
	uc := ownedBy("cust-9")
	h := rest(uc)
	resp, _ := getAs(t, h, handler.BasePath+"/p1", tokOperator)
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	resp, _ = getAs(t, h, handler.BasePath, tokOperator)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "", uc.customer, "the operator's list is unscoped without a filter")

	_, _ = getAs(t, h, handler.BasePath+"?relatedParty.id=cust-3", tokOperator)
	assert.Equal(t, "cust-3", uc.customer, "and honours the filter")
}

func TestRestAuth_CustomerReadsItsOwnProduct(t *testing.T) {
	resp, body := getAs(t, rest(ownedBy("cust-1")), handler.BasePath+"/p1", tokCustomer)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, `"id":"p1"`)

	resp, _ = getAs(t, rest(ownedBy("cust-1")), handler.BasePath+"/p1?relatedParty.id=cust-1", tokCustomer)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestRestAuth_AnotherCustomersProductLooksLikeAnUnknownOne(t *testing.T) {
	foreign, foreignBody := getAs(t, rest(ownedBy("cust-1")), handler.BasePath+"/p1", tokOther)
	_, unknownBody := getAs(t, rest(&fakeUC{err: domain.ErrNotFound}), handler.BasePath+"/p1", tokOther)
	assert.Equal(t, http.StatusNotFound, foreign.StatusCode)
	assert.Equal(t, unknownBody, foreignBody, "a foreign product and an unknown id answer identically")

	// A product with no customer is nobody's, and a filter naming someone else does not widen access.
	resp, _ := getAs(t, rest(ownedBy("")), handler.BasePath+"/p1", tokCustomer)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	resp, _ = getAs(t, rest(ownedBy("cust-1")), handler.BasePath+"/p1?relatedParty.id=cust-2", tokCustomer)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	resp, _ = getAs(t, rest(ownedBy("cust-1")), handler.BasePath+"/p1?relatedParty.id=", tokCustomer)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestRestAuth_CustomerListsOnlyItsOwnProducts(t *testing.T) {
	uc := ownedBy("cust-1")
	h := rest(uc)

	resp, body := getAs(t, h, handler.BasePath, tokCustomer)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, `"id":"p1"`)
	assert.Equal(t, "cust-1", uc.customer, "the customer's own id is the filter, though none was sent")

	uc.customer = ""
	resp, _ = getAs(t, h, handler.BasePath+"?relatedParty.id=cust-1", tokCustomer)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "cust-1", uc.customer)

	uc.customer = ""
	resp, body = getAs(t, h, handler.BasePath+"?relatedParty.id=cust-2", tokCustomer)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "another customer's list is refused")
	assert.NotContains(t, body, `"id":"p1"`)
	assert.Equal(t, "", uc.customer, "and never reaches the use case")
}

func TestRestAuth_ReadIs403WithoutTheScopeOrACustomer(t *testing.T) {
	auth := fakeAuth{
		"no-scope":    {Subject: "u", CustomerID: "cust-1"},
		"other-scope": {Subject: "u", CustomerID: "cust-1", Scopes: []string{"order:read:any"}},
		"no-customer": {Subject: "u", Scopes: []string{handler.ScopeRead}},
	}
	uc := ownedBy("cust-1")
	h := handler.NewRestHandler(uc, auth).Handler()
	for token := range auth {
		for _, path := range []string{handler.BasePath + "/p1", handler.BasePath} {
			resp, body := getAs(t, h, path, token)
			assert.Equal(t, http.StatusForbidden, resp.StatusCode, token+" "+path)
			assert.Contains(t, body, `"code":"forbidden"`)
			assert.NotContains(t, body, `"id":"p1"`)
			assert.Contains(t, resp.Header.Get("WWW-Authenticate"), `error="insufficient_scope"`)
			assert.Contains(t, resp.Header.Get("WWW-Authenticate"), `scope="`+handler.ScopeRead+`"`)
		}
	}
}

func TestRestAuth_ScopeIsCheckedBeforeTheRequestIsValidated(t *testing.T) {
	h := handler.NewRestHandler(&fakeUC{}, fakeAuth{"t": {Subject: "u"}}).Handler()
	for _, path := range []string{handler.BasePath + "?limit=0", handler.BasePath + "?relatedParty.id=", handler.BasePath + "/p1?relatedParty.id="} {
		resp, _ := getAs(t, h, path, "t")
		assert.Equal(t, http.StatusForbidden, resp.StatusCode, "a caller without the scope learns nothing from a 400: "+path)
	}
}
