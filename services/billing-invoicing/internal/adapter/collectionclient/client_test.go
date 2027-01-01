package collectionclient_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/billing-invoicing/internal/adapter/collectionclient"
	"tmf/services/billing-invoicing/internal/adapter/tokenrefresh"
	"tmf/services/billing-invoicing/internal/core/domain"
)

type tokens struct {
	token string
	err   error
}

func (s *tokens) Token(context.Context) (string, error) { return s.token, s.err }

var charge = domain.CollectionCharge{CustomerID: "cust-1", BillID: "b-1", Currency: "EUR", Amount: 3630,
	BillIssuedAt: time.Date(2026, 12, 10, 8, 0, 0, 0, time.FixedZone("EET", 2*3600))}

func serve(t *testing.T, status int, body string, seen *http.Request, seenBody *string) *collectionclient.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = *r.Clone(context.Background())
			raw, _ := io.ReadAll(r.Body)
			*seenBody = string(raw)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return collectionclient.New(srv.URL, 2*time.Second, &tokens{token: "service-token"})
}

func TestCollect_AskForTheBillWithTheServicesTokenAndNoPaymentMethod(t *testing.T) {
	var req http.Request
	var body string
	c := serve(t, http.StatusCreated, `{"id":"pay-1","status":"done"}`, &req, &body)

	res, err := c.Collect(context.WithValue(context.Background(), rabbitmq.ContextKeyCorrelationID, "corr-1"), charge)

	require.NoError(t, err)
	assert.Equal(t, domain.CollectionResult{Paid: true, PaymentID: "pay-1"}, res)
	assert.Equal(t, http.MethodPost, req.Method)
	assert.Equal(t, collectionclient.Path, req.URL.Path)
	assert.Equal(t, "Bearer service-token", req.Header.Get("Authorization"))
	assert.Equal(t, "corr-1", req.Header.Get(rabbitmq.HeaderCorrelationID))
	assert.JSONEq(t, `{"customerId":"cust-1","bill":{"id":"b-1"},"billIssuedAt":"2026-12-10T06:00:00Z","amount":{"unit":"EUR","value":36.30}}`, body,
		"customer, bill, the time it was issued and amount: never a payment method")
}

func TestCollect_TheAnswersOfAccountPayment(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   domain.CollectionResult
	}{
		"captured":            {201, `{"id":"p","status":"done"}`, domain.CollectionResult{Paid: true, PaymentID: "p"}},
		"replayed":            {200, `{"id":"p","status":"done"}`, domain.CollectionResult{Paid: true, PaymentID: "p"}},
		"refunded since":      {200, `{"id":"p","status":"refunded"}`, domain.CollectionResult{Paid: true, PaymentID: "p"}},
		"voided since":        {200, `{"id":"p","status":"voided"}`, domain.CollectionResult{Paid: true, PaymentID: "p"}},
		"declined":            {201, `{"id":"p","status":"declined","statusReason":"InsufficientFunds"}`, domain.CollectionResult{Reason: "InsufficientFunds"}},
		"declined, no reason": {201, `{"id":"p","status":"declined"}`, domain.CollectionResult{Reason: domain.CollectDeclined}},
		"no payment method":   {409, `{"code":"noPaymentMethod"}`, domain.CollectionResult{Reason: domain.CollectNoPaymentMethod}},
		"no account":          {422, `{"code":"unknownAccount"}`, domain.CollectionResult{Reason: domain.CollectNoBillingAccount}},
		"account not active":  {422, `{"code":"accountNotActive"}`, domain.CollectionResult{Reason: domain.CollectAccountNotActive}},
		"no consent":          {409, `{"code":"noConsent"}`, domain.CollectionResult{NotCharged: true, Reason: domain.CollectNoConsent}},
		"consent withdrawn":   {409, `{"code":"consentWithdrawn"}`, domain.CollectionResult{NotCharged: true, Reason: domain.CollectConsentWithdrawn}},
		"consent after bill":  {409, `{"code":"consentAfterBill"}`, domain.CollectionResult{NotCharged: true, Reason: domain.CollectConsentAfterBill}},
		"key reused":          {422, `{"code":"idempotencyKeyReused"}`, domain.CollectionResult{Reason: domain.CollectRejected}},
		"bad request":         {400, `{"code":"badRequest"}`, domain.CollectionResult{Reason: domain.CollectRejected}},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := serve(t, tc.status, tc.body, nil, nil).Collect(context.Background(), charge)
			require.NoError(t, err)
			assert.Equal(t, tc.want, res)
		})
	}
}

func TestCollect_AnythingThatMayPassIsUnavailable(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"server error":          {500, `{"code":"internalError"}`},
		"timeout upstream":      {503, `{"code":"unavailable"}`},
		"token refused":         {401, ``},
		"scope refused":         {403, `{"code":"forbidden"}`},
		"unknown code":          {422, `{"code":"somethingNew"}`},
		"error without a body":  {502, `<html>bad gateway</html>`},
		"answer is not payment": {200, `{"x":1}`},
		"answer is not json":    {201, `nope`},
		"unknown status":        {200, `{"id":"p","status":"pending"}`},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := serve(t, tc.status, tc.body, nil, nil).Collect(context.Background(), charge)
			assert.ErrorIs(t, err, domain.ErrCollectionUnavailable)
		})
	}
}

func TestCollect_ATokenThatCannotBeHadSendsNothing(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer srv.Close()
	c := collectionclient.New(srv.URL, time.Second, &tokens{err: errors.New("issuer down")})

	_, err := c.Collect(context.Background(), charge)

	assert.ErrorIs(t, err, domain.ErrCollectionUnavailable)
	assert.ErrorContains(t, err, "issuer down")
	assert.False(t, called)
}

func TestCollect_ATransportFailureAndABadRequestAreUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()
	_, err := collectionclient.New(url, time.Second, &tokens{token: "t"}).Collect(context.Background(), charge)
	assert.ErrorIs(t, err, domain.ErrCollectionUnavailable, "connection refused")

	_, err = collectionclient.New("http://bad host", time.Second, &tokens{token: "t"}).Collect(context.Background(), charge)
	assert.ErrorIs(t, err, domain.ErrCollectionUnavailable, "a base that is no URL")

	short := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte(`{"id"`))
	}))
	defer short.Close()
	_, err = collectionclient.New(short.URL, time.Second, &tokens{token: "t"}).Collect(context.Background(), charge)
	assert.ErrorIs(t, err, domain.ErrCollectionUnavailable, "a body cut short")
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

func TestCollect_A401DropsTheTokenAndTheChargeIsRepeatedOnceWithANewOneAndTheSameBody(t *testing.T) {
	var auth, bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		auth, bodies = append(auth, r.Header.Get("Authorization")), append(bodies, string(b))
		if len(auth) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"pay-1","status":"done"}`))
	}))
	t.Cleanup(srv.Close)

	res, err := collectionclient.New(srv.URL, 2*time.Second, &issuer{}).Collect(context.Background(), charge)

	require.NoError(t, err)
	assert.True(t, res.Paid)
	assert.Equal(t, []string{"Bearer tok-1", "Bearer tok-2"}, auth)
	require.Len(t, bodies, 2)
	assert.Equal(t, bodies[0], bodies[1])
}
