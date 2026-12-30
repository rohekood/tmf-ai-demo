package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth"
	"tmf/pkg/apiauth/apiauthtest"
	"tmf/pkg/audituser"
	"tmf/services/account-payment/internal/core/domain"
)

const refundPath = PaymentPath + "/p1/refund"

// refundFixture is the refund route over a stub use case, a recording publisher and a test issuer.
type refundFixture struct {
	stub *stub
	out  *recordingReplier
	iss  *apiauthtest.Issuer
	auth apiauth.Authenticator
}

func newRefundFixture(t *testing.T) *refundFixture {
	t.Helper()
	s := newStub()
	s.payment.BillID = "bill-1"
	s.payment.Status = domain.PaymentRefunded
	s.payment.RefundReference = "rf-1"
	s.refund = domain.BillRefundResult{Outcome: domain.BillRefunded, Payment: s.payment, CustomerID: "cust-1"}
	iss := apiauthtest.New(t)
	auth, err := apiauth.New(iss.Config())
	require.NoError(t, err)
	return &refundFixture{stub: s, out: &recordingReplier{}, iss: iss, auth: auth}
}

func (f *refundFixture) do(t *testing.T, token, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	NewRestHandler(f.stub, WithOperatorRefund(f.auth, f.out)).Handler().ServeHTTP(rec, req)
	return rec
}

func (f *refundFixture) operator() string {
	return f.iss.Token(apiauthtest.Claims{Sub: "operator-7", Scopes: []string{ScopeRefundAny}})
}

func TestRefundRouteDoesNotExistWithoutAnAuthenticator(t *testing.T) {
	rec := do(t, newStub(), http.MethodPost, refundPath, `{"reason":"x"}`)
	// The generic 404: the route is never registered, so it cannot be reached unauthenticated.
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestRefundRequiresAValidTokenWithTheScope(t *testing.T) {
	f := newRefundFixture(t)
	good := f.operator()

	for name, token := range map[string]string{"none": "", "forged": "forged", "bad signature": good[:len(good)-2] + "xx"} {
		rec := f.do(t, token, http.MethodPost, refundPath, `{"reason":"x"}`)
		assert.Equal(t, http.StatusUnauthorized, rec.Code, name)
	}
	for name, token := range map[string]string{
		"no scope":         f.iss.Token(apiauthtest.Claims{Sub: "someone"}),
		"read scope":       f.iss.Token(apiauthtest.Claims{Sub: "someone", Scopes: []string{"payment:read:any"}}),
		"a customer's own": f.iss.Token(apiauthtest.Claims{Sub: "c", Customer: "cust-1", Scopes: []string{"payment:refund"}}),
	} {
		// A malformed body must not matter: the scope is checked first.
		rec := f.do(t, token, http.MethodPost, refundPath, "{not json")
		assert.Equal(t, http.StatusForbidden, rec.Code, name)
		assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `scope="`+ScopeRefundAny+`"`)
	}
	assert.Empty(t, f.stub.gotRefundID, "the use case was never called")
	assert.Empty(t, f.out.out, "nothing was published")
}

func TestRefundGivesThePaymentBackAndAnnouncesIt(t *testing.T) {
	f := newRefundFixture(t)
	rec := f.do(t, f.operator(), http.MethodPost, refundPath, `{"reason":" customer paid twice "}`)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "p1", f.stub.gotRefundID)
	assert.Equal(t, "operator-7", audituser.FromContext(f.stub.gotRefundCtx, "fallback"), "the audit user is the token's subject")
	m := decodeMap(t, rec)
	assert.Equal(t, "refunded", m["status"])
	assert.Empty(t, rec.Header().Get(ReplayedHeader))
	assert.Equal(t, []published{{"ex.domain.order", "evt.payment.refunded", map[string]any{
		"paymentId": "p1", "billingAccountId": accountID, "customerId": "cust-1", "billId": "bill-1", "result": "refunded",
		"amount": map[string]string{"value": "12.50", "currency": "EUR"}, "reference": "rf-1",
	}}}, f.out.out)
}

func TestRefundRepeatedIsAnsweredAgainAndAnnouncedAgain(t *testing.T) {
	f := newRefundFixture(t)
	f.stub.refund.Outcome = domain.BillAlreadyRefunded
	rec := f.do(t, f.operator(), http.MethodPost, refundPath, `{"reason":"retry"}`)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "true", rec.Header().Get(ReplayedHeader))
	require.Len(t, f.out.out, 1, "re-announced: the first notice may have failed")
	assert.Equal(t, "already_refunded", f.out.out[0].body.(map[string]any)["result"])
}

func TestRefundNoticeFailureIsABadGatewayAndRepeatable(t *testing.T) {
	f := newRefundFixture(t)
	f.out.err = errors.New("broker down")
	rec := f.do(t, f.operator(), http.MethodPost, refundPath, `{"reason":"x"}`)

	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.Equal(t, "noticeNotPublished", decodeMap(t, rec)["code"])
}

func TestRefundRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		err    error
		status int
		code   string
	}{
		"not json":          {"{not json", nil, 400, "badRequest"},
		"unknown field":     {`{"reason":"x","amount":1}`, nil, 400, "badRequest"},
		"no reason":         {`{}`, nil, 400, "badRequest"},
		"blank reason":      {`{"reason":"  "}`, nil, 400, "badRequest"},
		"reason too long":   {`{"reason":"` + strings.Repeat("a", 256) + `"}`, nil, 400, "badRequest"},
		"unknown payment":   {`{"reason":"x"}`, domain.ErrNotFound, 404, "notFound"},
		"checkout payment":  {`{"reason":"x"}`, domain.ErrNotBillPayment, 422, "notBillPayment"},
		"voided or decline": {`{"reason":"x"}`, domain.ErrNotRefundable, 409, "notRefundable"},
		"gateway refused":   {`{"reason":"x"}`, domain.ErrRefundDeclined, 422, "refundDeclined"},
		"timed out":         {`{"reason":"x"}`, context.DeadlineExceeded, 503, "unavailable"},
		"storage":           {`{"reason":"x"}`, errors.New("db"), 500, "internalError"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRefundFixture(t)
			f.stub.err = tc.err
			rec := f.do(t, f.operator(), http.MethodPost, refundPath, tc.body)
			assert.Equal(t, tc.status, rec.Code, rec.Body.String())
			assert.Equal(t, tc.code, decodeMap(t, rec)["code"])
			assert.Empty(t, f.out.out, "nothing is announced for a refusal")
		})
	}
}

// Only POST is a refund: a GET of the same path is the API's generic 404 (the open part of the API
// answers an unknown route that way), and nothing is refunded.
func TestRefundIsPostOnly(t *testing.T) {
	f := newRefundFixture(t)
	assert.Equal(t, http.StatusNotFound, f.do(t, f.operator(), http.MethodGet, refundPath, "").Code)
	assert.Empty(t, f.stub.gotRefundID)
}
