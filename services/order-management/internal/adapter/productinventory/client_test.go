package productinventory_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/order-management/internal/adapter/productinventory"
	"tmf/services/order-management/internal/core/domain"
)

type tokens struct {
	token string
	err   error
}

func (t tokens) Token(context.Context) (string, error) { return t.token, t.err }

const productDoc = `{"id":"p1","status":"created","productOffering":{"id":"off-1"},
 "relatedParty":[{"id":"x","role":"other"},{"id":"cust-1","role":"customer"}],
 "productOrderItem":[{"productOrderId":"o1","orderItemId":"i1"}]}`

func serve(status int, body string, seen *http.Request) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = *r.Clone(context.Background())
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

func TestProduct_ReadsTheOwnerAndTheOrderItemWithTheServiceToken(t *testing.T) {
	var seen http.Request
	srv := serve(http.StatusOK, productDoc, &seen)
	defer srv.Close()

	p, err := productinventory.New(srv.URL+"/", srv.Client(), tokens{token: "tok"}).Product(context.Background(), "p1")

	require.NoError(t, err)
	assert.Equal(t, domain.OwnedProduct{ID: "p1", CustomerID: "cust-1", OfferingID: "off-1", Status: "created", OrderID: "o1", OrderItemID: "i1"}, p)
	assert.Equal(t, productinventory.ProductPath+"/p1", seen.URL.Path)
	assert.Equal(t, "Bearer tok", seen.Header.Get("Authorization"))
}

func TestProduct_AProductWithoutOfferingOrCustomerIsStillRead(t *testing.T) {
	srv := serve(http.StatusOK, `{"id":"p1","status":"created","productOrderItem":[{"productOrderId":"o1","orderItemId":"i1"}]}`, nil)
	defer srv.Close()

	p, err := productinventory.New(srv.URL, srv.Client(), tokens{token: "t"}).Product(context.Background(), "p1")

	require.NoError(t, err)
	assert.Empty(t, p.CustomerID)
	assert.Empty(t, p.OfferingID)
}

func TestProduct_A404IsNotFoundAnythingElseIsUnavailable(t *testing.T) {
	notFound := serve(http.StatusNotFound, `{}`, nil)
	defer notFound.Close()
	_, err := productinventory.New(notFound.URL, notFound.Client(), tokens{token: "t"}).Product(context.Background(), "p1")
	assert.ErrorIs(t, err, domain.ErrProductNotFound)

	for name, c := range map[string]struct {
		status int
		body   string
	}{
		"server error":  {http.StatusInternalServerError, ``},
		"not json":      {http.StatusOK, `{`},
		"no order item": {http.StatusOK, `{"id":"p1"}`},
		"no id":         {http.StatusOK, `{"productOrderItem":[{"productOrderId":"o"}]}`},
	} {
		srv := serve(c.status, c.body, nil)
		_, err := productinventory.New(srv.URL, srv.Client(), tokens{token: "t"}).Product(context.Background(), "p1")
		srv.Close()
		assert.ErrorIs(t, err, domain.ErrProductInventoryUnavailable, name)
	}
}

func TestProduct_TransportAndTokenFailuresAreUnavailable(t *testing.T) {
	srv := serve(http.StatusOK, productDoc, nil)
	url := srv.URL
	srv.Close()
	_, err := productinventory.New(url, http.DefaultClient, tokens{token: "t"}).Product(context.Background(), "p1")
	assert.ErrorIs(t, err, domain.ErrProductInventoryUnavailable, "nothing listens")

	live := serve(http.StatusOK, productDoc, nil)
	defer live.Close()
	_, err = productinventory.New(live.URL, live.Client(), tokens{err: errors.New("no token")}).Product(context.Background(), "p1")
	assert.ErrorIs(t, err, domain.ErrProductInventoryUnavailable)
	assert.ErrorContains(t, err, "service token")

	_, err = productinventory.New("http://bad host", live.Client(), tokens{token: "t"}).Product(context.Background(), "p1")
	assert.ErrorIs(t, err, domain.ErrProductInventoryUnavailable, "a request that cannot be built")
}
