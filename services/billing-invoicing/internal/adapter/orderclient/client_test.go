package orderclient_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/billing-invoicing/internal/adapter/orderclient"
	"tmf/services/billing-invoicing/internal/adapter/tokenrefresh"
	"tmf/services/billing-invoicing/internal/core/domain"
)

type tokens struct {
	token string
	err   error
}

func (s *tokens) Token(context.Context) (string, error) { return s.token, s.err }

func client(t *testing.T, h http.HandlerFunc) *orderclient.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return orderclient.New(srv.URL, 2*time.Second, &tokens{token: "tok"})
}

const completed = `{"id":"o1","externalId":"saga-1","state":"completed","relatedParty":[{"id":"staff","role":"agent"},{"id":"c1","role":"customer"}]}`

func TestCompletedOrder_ReadsTheSagaAndTheCustomerOfACompletedOrder(t *testing.T) {
	var path, auth, corr string
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		path, auth, corr = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get(rabbitmq.HeaderCorrelationID)
		_, _ = fmt.Fprint(w, completed)
	})
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyCorrelationID, "corr-1")

	got, ok, err := c.CompletedOrder(ctx, "o1")

	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, domain.OrderCompletedEvent{SagaID: "saga-1", OrderID: "o1", CustomerID: "c1"}, got)
	assert.Equal(t, "/tmf-api/productOrderingManagement/v4/productOrder/o1", path)
	assert.Equal(t, "Bearer tok", auth)
	assert.Equal(t, "corr-1", corr)
}

func TestCompletedOrder_EscapesTheOrderIDInThePath(t *testing.T) {
	var raw string
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		raw = r.URL.EscapedPath()
		w.WriteHeader(http.StatusNotFound)
	})

	_, ok, err := c.CompletedOrder(context.Background(), "a/b?c")

	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, "/tmf-api/productOrderingManagement/v4/productOrder/a%2Fb%3Fc", raw)
}

func TestCompletedOrder_AnOrderThatIsNotCompletedOrUnknownIsNotFound(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"unknown": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) },
		"acknowledged": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"id":"o1","externalId":"s","state":"acknowledged"}`)
		},
		"cancelled": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"id":"o1","externalId":"s","state":"cancelled"}`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, ok, err := client(t, h).CompletedOrder(context.Background(), "o1")
			require.NoError(t, err)
			assert.False(t, ok)
		})
	}
}

func TestCompletedOrder_ACompletedOrderWithoutACustomerHasNoCustomerID(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"id":"o1","externalId":"saga-1","state":"completed"}`)
	})

	got, ok, err := c.CompletedOrder(context.Background(), "o1")

	require.NoError(t, err)
	assert.True(t, ok)
	assert.Empty(t, got.CustomerID)
}

func TestCompletedOrder_Failures(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"401":      func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
		"403":      func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) },
		"500":      func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"not json": func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, "<html>") },
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			_, ok, err := client(t, h).CompletedOrder(context.Background(), "o1")
			require.Error(t, err)
			assert.False(t, ok)
		})
	}

	t.Run("token", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		defer srv.Close()
		_, _, err := orderclient.New(srv.URL, time.Second, &tokens{err: errors.New("no idp")}).CompletedOrder(context.Background(), "o1")
		assert.ErrorContains(t, err, "no token for order management")
	})
	t.Run("unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()
		_, _, err := orderclient.New(url, time.Second, &tokens{token: "tok"}).CompletedOrder(context.Background(), "o1")
		assert.Error(t, err)
	})
	t.Run("bad base url", func(t *testing.T) {
		_, _, err := orderclient.New("http://bad host", time.Second, &tokens{token: "tok"}).CompletedOrder(context.Background(), "o1")
		assert.Error(t, err)
	})
}

// issuer is a token source that hands out tok-1, tok-2, ... and drops its count on Invalidate.
type issuer struct{ n int }

func (s *issuer) Token(context.Context) (string, error) {
	s.n++
	return fmt.Sprintf("tok-%d", s.n), nil
}
func (s *issuer) TokenFor(ctx context.Context) (string, tokenrefresh.Handle, error) {
	tok, err := s.Token(ctx)
	return tok, 0, err
}
func (s *issuer) Invalidate(tokenrefresh.Handle) {}

func TestCompletedOrder_A401DropsTheTokenAndTheLookupIsRepeatedOnceWithANewOne(t *testing.T) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		if len(auth) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = fmt.Fprint(w, completed)
	}))
	t.Cleanup(srv.Close)

	_, ok, err := orderclient.New(srv.URL, 2*time.Second, &issuer{}).CompletedOrder(context.Background(), "o1")

	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, []string{"Bearer tok-1", "Bearer tok-2"}, auth)
}
