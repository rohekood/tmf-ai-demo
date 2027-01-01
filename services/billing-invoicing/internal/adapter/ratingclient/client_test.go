package ratingclient_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/billing-invoicing/internal/adapter/ratingclient"
	"tmf/services/billing-invoicing/internal/adapter/tokenrefresh"
	"tmf/services/billing-invoicing/internal/core/domain"
)

const full = `{"id":"%s","type":"oneTime","date":"2026-12-10T08:00:00Z","isBilled":false,"description":"order o1 item i1",
"taxExcludedAmount":{"unit":"EUR","value":198.00},"taxIncludedAmount":{"unit":"EUR","value":217.80},
"appliedTax":[{"taxRate":0.1000,"taxAmount":{"unit":"EUR","value":19.80}}],
"characteristic":[{"name":"orderId","value":"o1"},{"name":"itemId","value":"i1"},{"name":"offeringId","value":"off-1"},
{"name":"quantity","value":"2"},{"name":"unitAmount","value":"99.00"}]}`

// tokens is a TokenSource that answers a fixed token or error and counts its calls.
type tokens struct {
	token string
	err   error
	calls int
}

func (s *tokens) Token(context.Context) (string, error) {
	s.calls++
	return s.token, s.err
}

func client(t *testing.T, h http.HandlerFunc) *ratingclient.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return ratingclient.New(srv.URL, 2*time.Second, &tokens{token: "tok"})
}

func TestCharges_SendsTheBearerTokenOnEveryPage(t *testing.T) {
	var auth []string
	src := &tokens{token: "service-token"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		w.Header().Set("X-Total-Count", "2")
		if r.URL.Query().Get("offset") == "0" {
			_, _ = fmt.Fprintf(w, "[%s]", fmt.Sprintf(full, "a"))
			return
		}
		_, _ = fmt.Fprintf(w, "[%s]", fmt.Sprintf(full, "b"))
	}))
	defer srv.Close()

	got, err := ratingclient.New(srv.URL, 2*time.Second, src).Charges(context.Background(), "c1")

	require.NoError(t, err)
	assert.Len(t, got, 2)
	assert.Equal(t, []string{"Bearer service-token", "Bearer service-token"}, auth)
}

func TestCharges_ATokenFailureIsChargesUnavailableAndRatingIsNeverCalled(t *testing.T) {
	reached := 0
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached++ }))
	defer srv.Close()
	src := &tokens{err: errors.New("token endpoint answered 503")}

	got, err := ratingclient.New(srv.URL, 2*time.Second, src).Charges(context.Background(), "c1")

	assert.Nil(t, got)
	assert.ErrorIs(t, err, domain.ErrChargesUnavailable)
	assert.ErrorContains(t, err, "token endpoint answered 503")
	assert.Equal(t, 1, src.calls)
	assert.Zero(t, reached, "no request without a credential")
}

func TestCharges_ReadsEveryPageOfTheBillingAccount(t *testing.T) {
	var offsets []string
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/tmf-api/customerBillManagement/v4/appliedCustomerBillingRate", r.URL.Path)
		assert.Equal(t, "c 1&x", r.URL.Query().Get("billingAccount.id"), "the account id is escaped")
		assert.Equal(t, "500", r.URL.Query().Get("limit"))
		assert.Equal(t, "corr-1", r.Header.Get(rabbitmq.HeaderCorrelationID))
		offsets = append(offsets, r.URL.Query().Get("offset"))
		w.Header().Set("X-Total-Count", "3")
		if r.URL.Query().Get("offset") == "0" {
			_, _ = fmt.Fprintf(w, "[%s,%s]", fmt.Sprintf(full, "a"), fmt.Sprintf(full, "b"))
			return
		}
		_, _ = fmt.Fprintf(w, "[%s]", fmt.Sprintf(full, "c"))
	})

	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyCorrelationID, "corr-1")
	got, err := c.Charges(ctx, "c 1&x")

	require.NoError(t, err)
	assert.Equal(t, []string{"0", "2"}, offsets)
	require.Len(t, got, 3)
	assert.Equal(t, domain.RatedCharge{
		ID: "a", Type: "oneTime", Date: "2026-12-10T08:00:00Z", Currency: "EUR", Net: "198.00", Tax: "19.80", Gross: "217.80",
		TaxRate: "0.1000", Description: "order o1 item i1", OrderID: "o1", ItemID: "i1", OfferingID: "off-1", Quantity: "2",
	}, got[0])
}

func TestCharges_AnUnknownTaxRateStaysUnknown(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Total-Count", "3")
		_, _ = fmt.Fprint(w, `[
{"id":"null-rate","appliedTax":[{"taxRate":null,"taxAmount":{"unit":"EUR","value":0}}]},
{"id":"no-rate","appliedTax":[{"taxAmount":{"unit":"EUR","value":0}}]},
{"id":"no-tax","appliedTax":[]}]`)
	})

	got, err := c.Charges(context.Background(), "c1")

	require.NoError(t, err)
	require.Len(t, got, 3)
	for _, rc := range got {
		assert.Empty(t, rc.TaxRate, rc.ID+": an unknown rate is never read as 0")
	}
}

func TestCharges_Failures(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"status":   func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"no total": func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, "[]") },
		"not a list": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("X-Total-Count", "1")
			_, _ = fmt.Fprint(w, "{}")
		},
		"too many": func(w http.ResponseWriter, r *http.Request) {
			// Always one more charge than was asked for so far.
			off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			w.Header().Set("X-Total-Count", strconv.Itoa(off+500+1))
			items := make([]string, 500)
			for i := range items {
				items[i] = `{"id":"x"}`
			}
			_, _ = fmt.Fprintf(w, "[%s]", strings.Join(items, ","))
		},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := client(t, h).Charges(context.Background(), "c1")
			assert.ErrorIs(t, err, domain.ErrChargesUnavailable)
		})
	}

	t.Run("unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		url := srv.URL
		srv.Close()
		_, err := ratingclient.New(url, time.Second, &tokens{token: "tok"}).Charges(context.Background(), "c1")
		assert.ErrorIs(t, err, domain.ErrChargesUnavailable)
	})
	t.Run("bad base url", func(t *testing.T) {
		_, err := ratingclient.New("http://bad host", time.Second, &tokens{token: "tok"}).Charges(context.Background(), "c1")
		assert.ErrorIs(t, err, domain.ErrChargesUnavailable)
	})
}

func TestCharges_AnEmptyPageEndsTheReadEvenIfTheTotalIsLarger(t *testing.T) {
	calls := 0
	c := client(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("X-Total-Count", "5")
		_, _ = fmt.Fprint(w, "[]")
	})

	got, err := c.Charges(context.Background(), "c1")

	require.NoError(t, err)
	assert.Empty(t, got)
	assert.Equal(t, 1, calls)
}

// issuer is a token source that hands out tok-1, tok-2, ... and can be invalidated.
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

func TestCharges_A401DropsTheTokenAndThePageIsRequestedOnceMoreWithANewOne(t *testing.T) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		if len(auth) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("X-Total-Count", "1")
		_, _ = fmt.Fprintf(w, "[%s]", fmt.Sprintf(full, "a"))
	}))
	defer srv.Close()

	got, err := ratingclient.New(srv.URL, 2*time.Second, &issuer{}).Charges(context.Background(), "c1")

	require.NoError(t, err)
	assert.Len(t, got, 1)
	assert.Equal(t, []string{"Bearer tok-1", "Bearer tok-2"}, auth)
}
