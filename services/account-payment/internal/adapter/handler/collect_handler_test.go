package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth"
	"tmf/pkg/apiauth/apiauthtest"
	"tmf/pkg/audituser"
	"tmf/services/account-payment/internal/core/domain"
)

const (
	collectBillID = "22222222-2222-2222-2222-222222222222"
	collectBody   = `{"customerId":"cust-1","bill":{"id":"` + collectBillID + `"},"billIssuedAt":"2026-12-10T08:00:00+02:00","amount":{"unit":"EUR","value":"36.30"}}`
)

type collectFixture struct {
	stub *stub
	iss  *apiauthtest.Issuer
	auth apiauth.Authenticator
}

func newCollectFixture(t *testing.T) *collectFixture {
	t.Helper()
	s := newStub()
	s.payment = domain.Payment{ID: "p1", AccountID: accountID, BillID: collectBillID, Status: domain.PaymentDone, Currency: "EUR", AmountMinor: 3630,
		IdempotencyKey: domain.BillKeyFor(collectBillID), PaymentMethodID: "tok_1"}
	iss := apiauthtest.New(t)
	auth, err := apiauth.New(iss.Config())
	require.NoError(t, err)
	return &collectFixture{stub: s, iss: iss, auth: auth}
}

func (f *collectFixture) do(t *testing.T, token, method, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, BillCollectionPath, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	NewRestHandler(f.stub, WithBillCollection(f.auth)).Handler().ServeHTTP(rec, req)
	return rec
}

func (f *collectFixture) service() string {
	return f.iss.Token(apiauthtest.Claims{Sub: "billing-invoicing", Scopes: []string{ScopeCollectAny}})
}

func TestCollectRouteDoesNotExistWithoutAnAuthenticator(t *testing.T) {
	rec := do(t, newStub(), http.MethodPost, BillCollectionPath, collectBody)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestCollectRequiresAValidTokenWithTheScope(t *testing.T) {
	f := newCollectFixture(t)
	good := f.service()
	for name, token := range map[string]string{"none": "", "forged": "forged", "bad signature": apiauthtest.Tamper(good)} {
		assert.Equal(t, http.StatusUnauthorized, f.do(t, token, http.MethodPost, collectBody).Code, name)
	}
	for name, token := range map[string]string{
		"no scope":         f.iss.Token(apiauthtest.Claims{Sub: "x"}),
		"refund scope":     f.iss.Token(apiauthtest.Claims{Sub: "x", Scopes: []string{ScopeRefundAny}}),
		"a customer's own": f.iss.Token(apiauthtest.Claims{Sub: "c", Customer: "cust-1", Scopes: []string{"payment:collect"}}),
	} {
		rec := f.do(t, token, http.MethodPost, "{not json")
		assert.Equal(t, http.StatusForbidden, rec.Code, name)
		assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `scope="`+ScopeCollectAny+`"`)
	}
	assert.Empty(t, f.stub.gotCollect.BillID, "the use case was never called")
}

func TestCollectChargesTheBill(t *testing.T) {
	f := newCollectFixture(t)
	rec := f.do(t, f.service(), http.MethodPost, collectBody)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, domain.CollectRequest{CustomerID: "cust-1", BillID: collectBillID, Currency: "EUR", AmountMinor: 3630,
		BillIssuedAt: time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)}, f.stub.gotCollect)
	assert.Equal(t, "billing-invoicing", audituser.FromContext(f.stub.gotCollectCtx, "fallback"))
	assert.Equal(t, PaymentPath+"/p1", rec.Header().Get("Location"))
	assert.Empty(t, rec.Header().Get(ReplayedHeader))
	m := decodeMap(t, rec)
	assert.Equal(t, "done", m["status"])
	assert.Equal(t, collectBillID, m["paymentItem"].([]any)[0].(map[string]any)["item"].(map[string]any)["id"])
}

func TestCollectRepeatedAnswersTheStoredPayment(t *testing.T) {
	f := newCollectFixture(t)
	f.stub.replayed = true
	rec := f.do(t, f.service(), http.MethodPost, collectBody)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "true", rec.Header().Get(ReplayedHeader))
	assert.Empty(t, rec.Header().Get("Location"))
}

func TestCollectRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		err    error
		status int
		code   string
	}{
		"not json":       {"{not json", nil, 400, "badRequest"},
		"unknown field":  {`{"customerId":"c","bill":{"id":"b"},"billIssuedAt":"2026-12-10T08:00:00Z","amount":{"unit":"EUR","value":"1"},"x":1}`, nil, 400, "badRequest"},
		"no customer":    {`{"bill":{"id":"b"},"billIssuedAt":"2026-12-10T08:00:00Z","amount":{"unit":"EUR","value":"1"}}`, nil, 400, "badRequest"},
		"no bill":        {`{"customerId":"c","billIssuedAt":"2026-12-10T08:00:00Z","amount":{"unit":"EUR","value":"1"}}`, nil, 400, "badRequest"},
		"no amount":      {`{"customerId":"c","bill":{"id":"b"},"billIssuedAt":"2026-12-10T08:00:00Z"}`, nil, 400, "badRequest"},
		"no issue time":  {`{"customerId":"c","bill":{"id":"b"},"amount":{"unit":"EUR","value":"1"}}`, nil, 400, "badRequest"},
		"no consent":     {collectBody, domain.ErrNoConsent, 409, "noConsent"},
		"withdrawn":      {collectBody, domain.ErrConsentWithdrawn, 409, "consentWithdrawn"},
		"after the bill": {collectBody, domain.ErrConsentAfterBill, 409, "consentAfterBill"},
		"bad amount":     {`{"customerId":"c","bill":{"id":"b"},"billIssuedAt":"2026-12-10T08:00:00Z","amount":{"unit":"EUR","value":"0"}}`, nil, 400, "badRequest"},
		"invalid":        {collectBody, domain.ErrInvalid, 400, "badRequest"},
		"no account":     {collectBody, domain.ErrUnknownAccount, 422, "unknownAccount"},
		"not active":     {collectBody, domain.ErrAccountNotActive, 422, "accountNotActive"},
		"key reused":     {collectBody, domain.ErrKeyReused, 422, "idempotencyKeyReused"},
		"no method":      {collectBody, domain.ErrNoPaymentMethod, 409, "noPaymentMethod"},
		"timed out":      {collectBody, context.DeadlineExceeded, 503, "unavailable"},
		"gateway/db":     {collectBody, errors.New("payment gateway: down"), 500, "internalError"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCollectFixture(t)
			f.stub.err = tc.err
			rec := f.do(t, f.service(), http.MethodPost, tc.body)
			assert.Equal(t, tc.status, rec.Code, rec.Body.String())
			assert.Equal(t, tc.code, decodeMap(t, rec)["code"])
		})
	}
}

func TestCollectIsPostOnly(t *testing.T) {
	f := newCollectFixture(t)
	assert.Equal(t, http.StatusNotFound, f.do(t, f.service(), http.MethodGet, "").Code)
}
