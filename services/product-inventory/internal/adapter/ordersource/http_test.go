package ordersource_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/product-inventory/internal/adapter/ordersource"
	"tmf/services/product-inventory/internal/core/domain"
)

func serve(t *testing.T, status int, body string) (*httptest.Server, *http.Request) {
	t.Helper()
	var got http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = *r.Clone(context.Background())
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func TestGetOrder_ReadsTheTMF622Order(t *testing.T) {
	srv, req := serve(t, http.StatusOK, `{"id":"o1","externalId":"s1","state":"acknowledged",
		"relatedParty":[{"id":"x","role":"other"},{"id":"u1","role":"customer"}],
		"productOrderItem":[{"id":"i1","offeringId":"off"}]}`)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyCorrelationID, "corr-1")

	// A trailing slash on the base URL is tolerated.
	o, err := ordersource.New(srv.URL+"/").GetOrder(ctx, "o1")

	require.NoError(t, err)
	assert.Equal(t, "/tmf-api/productOrderingManagement/v4/productOrder/o1", req.URL.Path)
	assert.Equal(t, "corr-1", req.Header.Get(rabbitmq.HeaderCorrelationID))
	assert.Equal(t, "o1", o.ID)
	assert.Equal(t, "s1", o.SagaID)
	assert.Equal(t, "u1", o.CustomerID)
	assert.JSONEq(t, `[{"id":"i1","offeringId":"off"}]`, string(o.Items))
}

func TestGetOrder_WithoutCustomerOrCorrelation(t *testing.T) {
	srv, req := serve(t, http.StatusOK, `{"id":"o1"}`)

	o, err := ordersource.New(srv.URL).GetOrder(context.Background(), "o1")

	require.NoError(t, err)
	assert.Empty(t, o.CustomerID)
	assert.Empty(t, req.Header.Get(rabbitmq.HeaderCorrelationID))
}

func TestGetOrder_Failures(t *testing.T) {
	t.Run("not found", func(t *testing.T) {
		srv, _ := serve(t, http.StatusNotFound, `{}`)
		_, err := ordersource.New(srv.URL).GetOrder(context.Background(), "o1")
		assert.True(t, errors.Is(err, domain.ErrOrderNotFound))
	})
	t.Run("server error", func(t *testing.T) {
		srv, _ := serve(t, http.StatusInternalServerError, `{}`)
		_, err := ordersource.New(srv.URL).GetOrder(context.Background(), "o1")
		require.Error(t, err)
		assert.False(t, errors.Is(err, domain.ErrOrderNotFound))
		assert.Contains(t, err.Error(), "500")
	})
	t.Run("client errors other than 404, 408 and 429 are permanent", func(t *testing.T) {
		for _, code := range []int{400, 401, 403, 410, 422} {
			srv, _ := serve(t, code, `{}`)
			_, err := ordersource.New(srv.URL).GetOrder(context.Background(), "o1")
			assert.ErrorIs(t, err, domain.ErrOrderRejected, code)
			assert.True(t, domain.Permanent(err), code)
			assert.False(t, errors.Is(err, domain.ErrOrderNotFound), code)
		}
	})
	t.Run("408, 429 and 5xx are transient", func(t *testing.T) {
		for _, code := range []int{408, 429, 500, 502, 503, 504} {
			srv, _ := serve(t, code, `{}`)
			_, err := ordersource.New(srv.URL).GetOrder(context.Background(), "o1")
			require.Error(t, err, code)
			assert.False(t, domain.Permanent(err), code)
		}
	})
	t.Run("bad body", func(t *testing.T) {
		srv, _ := serve(t, http.StatusOK, `{`)
		_, err := ordersource.New(srv.URL).GetOrder(context.Background(), "o1")
		assert.ErrorContains(t, err, "decode order")
	})
	t.Run("unreachable", func(t *testing.T) {
		srv, _ := serve(t, http.StatusOK, `{}`)
		url := srv.URL
		srv.Close()
		_, err := ordersource.New(url).GetOrder(context.Background(), "o1")
		assert.ErrorContains(t, err, "get order")
	})
	t.Run("bad url", func(t *testing.T) {
		_, err := ordersource.New("http://bad host").GetOrder(context.Background(), "o1")
		assert.ErrorContains(t, err, "build order request")
	})
}
