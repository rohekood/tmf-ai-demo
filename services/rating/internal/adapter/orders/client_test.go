package orders_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/rating/internal/adapter/orders"
	"tmf/services/rating/internal/core/domain"
)

const orderID = "7b1e7a52-3c53-4c0f-8d55-0e1f4c2f6a11"

type tokens struct {
	tok string
	err error
}

func (t tokens) Token(context.Context) (string, error) { return t.tok, t.err }

func client(t *testing.T, h http.HandlerFunc) *orders.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := orders.New(srv.URL+"/", tokens{tok: "svc-token"}, srv.Client())
	require.NoError(t, err)
	return c
}

func TestCompletedOrder_ReadsTheStoredOrderAsItsServiceWithItsToken(t *testing.T) {
	var gotPath, gotAuth string
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"id":"` + orderID + `","state":"completed","relatedParty":[{"id":"x","role":"seller"},{"id":"cust-1","role":"customer"}],
			"productOrderItem":[{"id":"i-1","itemPrice":[{"priceType":"recurring","unitPrice":10}]}]}`))
	})

	e, err := c.CompletedOrder(context.Background(), orderID)

	require.NoError(t, err)
	assert.Equal(t, orders.Path+"/"+orderID, gotPath)
	assert.Equal(t, "Bearer svc-token", gotAuth)
	assert.Equal(t, orderID, e.OrderID)
	assert.Equal(t, "cust-1", e.CustomerID)
	assert.JSONEq(t, `[{"id":"i-1","itemPrice":[{"priceType":"recurring","unitPrice":10}]}]`, string(e.Items))
}

func TestCompletedOrder_AnOrderWithoutACustomerPartyHasNoCustomer(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"` + orderID + `","state":"completed"}`))
	})
	e, err := c.CompletedOrder(context.Background(), orderID)
	require.NoError(t, err)
	assert.Empty(t, e.CustomerID)
}

func TestCompletedOrder_AnOrderWithSeveralCustomersIsRefused(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"` + orderID + `","state":"completed","relatedParty":[{"id":"c-1","role":"customer"},{"id":"c-2","role":"customer"}]}`))
	})
	_, err := c.CompletedOrder(context.Background(), orderID)
	require.ErrorIs(t, err, domain.ErrInvalidRating)
	assert.ErrorContains(t, err, "several customers")
}

func TestCompletedOrder_UnknownAndNotCompleted(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, _ *http.Request) { http.NotFound(w, nil) })
	_, err := c.CompletedOrder(context.Background(), orderID)
	assert.ErrorIs(t, err, domain.ErrNotFound)

	for _, state := range []string{"acknowledged", "held", "cancelled", ""} {
		c = client(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"id":"` + orderID + `","state":"` + state + `"}`))
		})
		_, err = c.CompletedOrder(context.Background(), orderID)
		assert.ErrorIs(t, err, domain.ErrOrderNotCompleted, state)
	}
}

func TestCompletedOrder_EveryOtherFailureIsUnavailable(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"403":      func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) },
		"500":      func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"not json": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{`)) },
		"another one": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"id":"other","state":"completed"}`))
		},
	} {
		_, err := client(t, h).CompletedOrder(context.Background(), orderID)
		assert.ErrorIs(t, err, domain.ErrOrdersUnavailable, name)
	}

	srv := httptest.NewServer(http.NotFoundHandler())
	c, err := orders.New(srv.URL, tokens{tok: "t"}, nil)
	require.NoError(t, err)
	srv.Close()
	_, err = c.CompletedOrder(context.Background(), orderID)
	assert.ErrorIs(t, err, domain.ErrOrdersUnavailable, "connection refused")

	c, err = orders.New("http://om", tokens{err: errors.New("no token")}, nil)
	require.NoError(t, err)
	_, err = c.CompletedOrder(context.Background(), orderID)
	assert.ErrorIs(t, err, domain.ErrOrdersUnavailable, "no token")
}

func TestNew_RefusesAURLThatIsNotAbsoluteHTTP(t *testing.T) {
	for _, u := range []string{"", "order-management:8080", "ftp://om", "http://", "://x"} {
		_, err := orders.New(u, tokens{}, nil)
		assert.Error(t, err, u)
	}
}
