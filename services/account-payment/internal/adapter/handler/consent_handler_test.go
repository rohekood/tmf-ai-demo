package handler

import (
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

const consentID = "33333333-3333-3333-3333-333333333333"

const consentBodyJSON = `{"relatedParty":[{"id":"cust-1","role":"customer"}],"paymentMethod":{"id":"tok_1"},"consentText":{"id":"recurring-charge-v1"},"channel":"web","order":{"id":"order-1"}}`

var given = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

type consentFixture struct {
	stub *stub
	iss  *apiauthtest.Issuer
	auth apiauth.Authenticator
}

func newConsentFixture(t *testing.T) *consentFixture {
	t.Helper()
	s := newStub()
	s.consent = domain.Consent{ID: consentID, AccountID: accountID, CustomerID: "cust-1", PaymentMethodRef: "tok_1",
		TextVersion: "recurring-charge-v1", Channel: domain.ChannelWeb, OrderID: "order-1", GivenAt: given}
	s.created = true
	iss := apiauthtest.New(t)
	auth, err := apiauth.New(iss.Config())
	require.NoError(t, err)
	return &consentFixture{stub: s, iss: iss, auth: auth}
}

func (f *consentFixture) do(t *testing.T, token, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	NewRestHandler(f.stub, WithRecurringConsent(f.auth)).Handler().ServeHTTP(rec, req)
	return rec
}

func (f *consentFixture) service(scopes ...string) string {
	return f.iss.Token(apiauthtest.Claims{Sub: "bff", Scopes: scopes})
}

func (f *consentFixture) customer(customer string, scopes ...string) string {
	return f.iss.Token(apiauthtest.Claims{Sub: "user-1", Customer: customer, Scopes: scopes})
}

func TestConsentRoutesDoNotExistWithoutAnAuthenticator(t *testing.T) {
	rec := do(t, newStub(), http.MethodPost, ConsentPath, consentBodyJSON)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestConsentRoutesNeedATokenAndTheScopeBeforeAnythingIsRead(t *testing.T) {
	f := newConsentFixture(t)
	routes := []struct{ method, target, scope string }{
		{http.MethodPost, ConsentPath, ScopeConsentWrite},
		{http.MethodGet, ConsentPath, ScopeConsentRead},
		{http.MethodGet, ConsentPath + "/" + consentID, ScopeConsentRead},
		{http.MethodPost, ConsentPath + "/" + consentID + "/withdraw", ScopeConsentWrite},
	}
	for _, rt := range routes {
		assert.Equal(t, http.StatusUnauthorized, f.do(t, "", rt.method, rt.target, "{").Code, rt.target)
		assert.Equal(t, http.StatusUnauthorized, f.do(t, apiauthtest.Tamper(f.service(ScopeConsentWriteAny)), rt.method, rt.target, "{").Code)
		for name, token := range map[string]string{
			"no scope":                   f.service(),
			"read for a write, and back": f.service(ScopeConsentReadAny, ScopeConsentWriteAny)[:0] + f.service(otherScope(rt.scope)),
			"plain scope, no customer":   f.service(rt.scope),
			"collection scope":           f.service(ScopeCollectAny),
		} {
			rec := f.do(t, token, rt.method, rt.target, "{not json")
			assert.Equal(t, http.StatusForbidden, rec.Code, rt.target+" "+name)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `scope="`+rt.scope+`"`)
		}
	}
	assert.Empty(t, f.stub.gotConsent.PaymentMethodRef, "the use case was never called")
}

// otherScope is the scope of the opposite operation (a write token cannot read and the reverse).
func otherScope(scope string) string {
	if scope == ScopeConsentWrite {
		return ScopeConsentReadAny
	}
	return ScopeConsentWriteAny
}

func TestRecordConsentByAService(t *testing.T) {
	f := newConsentFixture(t)
	rec := f.do(t, f.service(ScopeConsentWriteAny), http.MethodPost, ConsentPath, consentBodyJSON)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, domain.ConsentRequest{CustomerID: "cust-1", PaymentMethodRef: "tok_1", TextVersion: "recurring-charge-v1",
		Channel: domain.ChannelWeb, OrderID: "order-1"}, f.stub.gotConsent)
	assert.Equal(t, "bff", audituser.FromContext(f.stub.gotCtx, "fallback"), "the token subject is the audit user")
	assert.Equal(t, ConsentPath+"/"+consentID, rec.Header().Get("Location"))
	m := decodeMap(t, rec)
	assert.Equal(t, "active", m["status"])
	assert.Equal(t, "RecurringPaymentConsent", m["@type"])
	assert.Equal(t, "recurring-charge-v1", m["consentText"].(map[string]any)["id"])
	assert.Equal(t, "tok_1", m["paymentMethod"].(map[string]any)["id"])
	assert.Equal(t, "order-1", m["order"].(map[string]any)["id"])
	assert.Equal(t, "cust-1", m["relatedParty"].([]any)[0].(map[string]any)["id"])
	assert.Equal(t, "2026-12-01T10:00:00Z", m["validFor"].(map[string]any)["startDateTime"])
	assert.NotContains(t, m["validFor"], "endDateTime")
}

func TestRecordConsentWithoutAnOrder(t *testing.T) {
	f := newConsentFixture(t)
	f.stub.consent.OrderID = ""
	body := strings.Replace(consentBodyJSON, `,"order":{"id":"order-1"}`, "", 1)
	rec := f.do(t, f.service(ScopeConsentWriteAny), http.MethodPost, ConsentPath, body)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Empty(t, f.stub.gotConsent.OrderID)
	assert.NotContains(t, decodeMap(t, rec), "order")
}

func TestRecordConsentByTheCustomerThemselves(t *testing.T) {
	f := newConsentFixture(t)
	rec := f.do(t, f.customer("cust-1", ScopeConsentWrite), http.MethodPost, ConsentPath, consentBodyJSON)
	assert.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	rec = f.do(t, f.customer("cust-2", ScopeConsentWrite), http.MethodPost, ConsentPath, consentBodyJSON)
	assert.Equal(t, http.StatusForbidden, rec.Code, "a customer records a consent for their own account only")
	assert.Equal(t, "forbidden", decodeMap(t, rec)["code"])
}

func TestRecordConsentRepeatedAnswersTheStoredOne(t *testing.T) {
	f := newConsentFixture(t)
	f.stub.created = false
	rec := f.do(t, f.service(ScopeConsentWriteAny), http.MethodPost, ConsentPath, consentBodyJSON)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "true", rec.Header().Get(ReplayedHeader))
	assert.Empty(t, rec.Header().Get("Location"))
}

func TestRecordConsentRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		err    error
		status int
		code   string
	}{
		"not json":                 {"{no", nil, 400, "badRequest"},
		"unknown field":            {strings.Replace(consentBodyJSON, `"channel"`, `"givenAt":"2020-01-01T00:00:00Z","channel"`, 1), nil, 400, "badRequest"},
		"no party":                 {`{"paymentMethod":{"id":"t"},"consentText":{"id":"v1"},"channel":"web"}`, nil, 400, "badRequest"},
		"party not customer":       {strings.Replace(consentBodyJSON, `"customer"`, `"payer"`, 1), nil, 400, "badRequest"},
		"no method":                {`{"relatedParty":[{"id":"c","role":"customer"}],"consentText":{"id":"v1"},"channel":"web"}`, nil, 400, "badRequest"},
		"no text":                  {`{"relatedParty":[{"id":"cust-1","role":"customer"}],"paymentMethod":{"id":"t"},"channel":"web"}`, nil, 400, "badRequest"},
		"invalid":                  {consentBodyJSON, domain.ErrInvalid, 400, "badRequest"},
		"no account":               {consentBodyJSON, domain.ErrUnknownAccount, 422, "unknownAccount"},
		"not the account's method": {consentBodyJSON, domain.ErrUnknownPaymentMethod, 422, "unknownPaymentMethod"},
		"changed while recorded":   {consentBodyJSON, domain.ErrConsentChanged, 409, "consentChanged"},
		"storage":                  {consentBodyJSON, errors.New("db down"), 500, "internalError"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newConsentFixture(t)
			f.stub.err = tc.err
			rec := f.do(t, f.service(ScopeConsentWriteAny), http.MethodPost, ConsentPath, tc.body)
			assert.Equal(t, tc.status, rec.Code, rec.Body.String())
			assert.Equal(t, tc.code, decodeMap(t, rec)["code"])
		})
	}
}

func TestGetConsentOwnershipAndUnknown(t *testing.T) {
	f := newConsentFixture(t)
	target := ConsentPath + "/" + consentID

	rec := f.do(t, f.customer("cust-1", ScopeConsentRead), http.MethodGet, target, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, consentID, decodeMap(t, rec)["id"])
	assert.Equal(t, http.StatusOK, f.do(t, f.service(ScopeConsentReadAny), http.MethodGet, target, "").Code)

	rec = f.do(t, f.customer("cust-2", ScopeConsentRead), http.MethodGet, target, "")
	assert.Equal(t, http.StatusNotFound, rec.Code, "another customer's consent is a 404 like an unknown id")

	f.stub.err = domain.ErrNotFound
	assert.Equal(t, http.StatusNotFound, f.do(t, f.service(ScopeConsentReadAny), http.MethodGet, target, "").Code)
}

func TestWithdrawConsent(t *testing.T) {
	f := newConsentFixture(t)
	f.stub.changed = true
	target := ConsentPath + "/" + consentID + "/withdraw"

	rec := f.do(t, f.customer("cust-1", ScopeConsentWrite), http.MethodPost, target, "")

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, consentID, f.stub.gotConsentID)
	assert.Equal(t, "user-1", audituser.FromContext(f.stub.gotCtx, "fallback"))
	assert.Empty(t, rec.Header().Get(ReplayedHeader))
	m := decodeMap(t, rec)
	assert.Equal(t, "withdrawn", m["status"])
	assert.Equal(t, "2026-12-20T00:00:00Z", m["validFor"].(map[string]any)["endDateTime"])

	f.stub.changed = false
	rec = f.do(t, f.service(ScopeConsentWriteAny), http.MethodPost, target, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "true", rec.Header().Get(ReplayedHeader), "withdrawing twice answers the first withdrawal")
}

func TestWithdrawConsentRefusals(t *testing.T) {
	f := newConsentFixture(t)
	target := ConsentPath + "/" + consentID + "/withdraw"

	assert.Equal(t, http.StatusNotFound, f.do(t, f.customer("cust-2", ScopeConsentWrite), http.MethodPost, target, "").Code,
		"another customer cannot withdraw it, and cannot tell that it exists")
	assert.Empty(t, f.stub.gotConsentID, "nothing was withdrawn")

	f.stub.err = domain.ErrNotFound
	assert.Equal(t, http.StatusNotFound, f.do(t, f.service(ScopeConsentWriteAny), http.MethodPost, target, "").Code)

	f.stub.err = nil
	f.stub.withdrawErr = errors.New("db down")
	assert.Equal(t, http.StatusInternalServerError, f.do(t, f.service(ScopeConsentWriteAny), http.MethodPost, target, "").Code)
}

func TestListConsents(t *testing.T) {
	f := newConsentFixture(t)
	withdrawn := f.stub.consent
	withdrawn.WithdrawnAt = given.Add(time.Hour)
	f.stub.consents = []domain.Consent{f.stub.consent, withdrawn}

	rec := f.do(t, f.service(ScopeConsentReadAny), http.MethodGet, ConsentPath+"?relatedParty.id=cust-1&limit=5&offset=1", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "2", rec.Header().Get("X-Result-Count"))
	assert.Equal(t, "cust-1", f.stub.gotFilter)
	assert.Equal(t, 1, f.stub.gotOffset)
	assert.Equal(t, 5, f.stub.gotLimit)

	f.do(t, f.service(ScopeConsentReadAny), http.MethodGet, ConsentPath, "")
	assert.Empty(t, f.stub.gotFilter, "a service may list every customer's")

	f.do(t, f.customer("cust-1", ScopeConsentRead), http.MethodGet, ConsentPath, "")
	assert.Equal(t, "cust-1", f.stub.gotFilter, "a customer who leaves the filter out reads their own")
	f.do(t, f.customer("cust-1", ScopeConsentRead), http.MethodGet, ConsentPath+"?relatedParty.id=cust-1", "")
	assert.Equal(t, "cust-1", f.stub.gotFilter)
}

func TestListConsentsRefusals(t *testing.T) {
	f := newConsentFixture(t)
	mine := f.customer("cust-1", ScopeConsentRead)
	assert.Equal(t, http.StatusForbidden, f.do(t, mine, http.MethodGet, ConsentPath+"?relatedParty.id=cust-2", "").Code)
	assert.Equal(t, http.StatusBadRequest, f.do(t, mine, http.MethodGet, ConsentPath+"?relatedParty.id=", "").Code)
	assert.Equal(t, http.StatusBadRequest, f.do(t, mine, http.MethodGet, ConsentPath+"?limit=0", "").Code)
	f.stub.err = errors.New("db down")
	assert.Equal(t, http.StatusInternalServerError, f.do(t, mine, http.MethodGet, ConsentPath, "").Code)
}
