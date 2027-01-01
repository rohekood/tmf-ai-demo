package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/account-payment/internal/core/domain"
)

var at = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

const accountID = "11111111-1111-1111-1111-111111111111"

// stub is a ports.UseCase whose answers a test scripts.
type stub struct {
	account  domain.Account
	payment  domain.Payment
	replayed bool
	err      error

	gotCustomer, gotName, gotDescription string
	gotRequest                           domain.CaptureRequest
	gotFilter                            string
	gotOffset, gotLimit                  int

	refund       domain.BillRefundResult
	gotRefundID  string
	gotRefundCtx context.Context

	gotCollect    domain.CollectRequest
	gotCollectCtx context.Context

	consent      domain.Consent
	consents     []domain.Consent
	created      bool
	changed      bool
	gotConsent   domain.ConsentRequest
	gotConsentID string
	gotCtx       context.Context
	withdrawErr  error
}

func (s *stub) RecordConsent(ctx context.Context, req domain.ConsentRequest) (domain.Consent, bool, error) {
	s.gotConsent, s.gotCtx = req, ctx
	return s.consent, s.created, s.err
}

func (s *stub) WithdrawConsent(ctx context.Context, id string) (domain.Consent, bool, error) {
	s.gotConsentID, s.gotCtx = id, ctx
	c := s.consent
	if s.changed {
		c.WithdrawnAt = time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	}
	return c, s.changed, s.withdrawErr
}

func (s *stub) GetConsent(context.Context, string) (domain.Consent, error) { return s.consent, s.err }

func (s *stub) ListConsents(_ context.Context, customerID string, offset, limit int) ([]domain.Consent, error) {
	s.gotFilter, s.gotOffset, s.gotLimit = customerID, offset, limit
	return s.consents, s.err
}

func (s *stub) CollectBill(ctx context.Context, req domain.CollectRequest) (domain.Payment, bool, error) {
	s.gotCollect, s.gotCollectCtx = req, ctx
	return s.payment, s.replayed, s.err
}

func (s *stub) CreateAccount(_ context.Context, customerID, name, description string) (domain.Account, error) {
	s.gotCustomer, s.gotName, s.gotDescription = customerID, name, description
	return s.account, s.err
}

func (s *stub) EnsureAccount(context.Context, string, string) (bool, error) { return false, s.err }

func (s *stub) SyncCustomer(context.Context, string, string, string) (bool, error) {
	return false, s.err
}

func (s *stub) GetAccount(context.Context, string) (domain.Account, error) { return s.account, s.err }

func (s *stub) ListAccounts(_ context.Context, customerID string, offset, limit int) ([]domain.Account, error) {
	s.gotFilter, s.gotOffset, s.gotLimit = customerID, offset, limit
	if s.err != nil {
		return nil, s.err
	}
	return []domain.Account{s.account}, nil
}

func (s *stub) CapturePayment(_ context.Context, req domain.CaptureRequest) (domain.Payment, bool, error) {
	s.gotRequest = req
	return s.payment, s.replayed, s.err
}

func (s *stub) AuthorizeSagaPayment(context.Context, domain.SagaPayment) (domain.SagaPaymentResult, error) {
	return domain.SagaPaymentResult{}, s.err
}

func (s *stub) VoidSagaPayment(context.Context, string, string) (string, error) { return "", s.err }

func (s *stub) CancelSagaPayment(context.Context, string, string) (domain.CancelPaymentResult, error) {
	return domain.CancelPaymentResult{}, s.err
}

func (s *stub) RefundBillPayment(ctx context.Context, id string) (domain.BillRefundResult, error) {
	s.gotRefundID, s.gotRefundCtx = id, ctx
	return s.refund, s.err
}

func (s *stub) GetPayment(context.Context, string) (domain.Payment, error) { return s.payment, s.err }

func (s *stub) ListPayments(_ context.Context, accountID string, offset, limit int) ([]domain.Payment, error) {
	s.gotFilter, s.gotOffset, s.gotLimit = accountID, offset, limit
	if s.err != nil {
		return nil, s.err
	}
	return []domain.Payment{s.payment}, nil
}

func newStub() *stub {
	return &stub{
		account: domain.Account{ID: accountID, CustomerID: "cust-1", Name: "Main", Description: "d", State: domain.AccountActive, CreatedAt: at, UpdatedAt: at},
		payment: domain.Payment{
			ID: "p1", AccountID: accountID, IdempotencyKey: "key-1", Name: "n", PaymentMethodID: "pm-1",
			Currency: "EUR", AmountMinor: 1250, Status: domain.PaymentDone, GatewayReference: "ref", PaymentDate: at,
		},
	}
}

func do(t *testing.T, s *stub, method, target, body string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	NewRestHandler(s).Handler().ServeHTTP(rec, req)
	return rec
}

func decodeMap(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &m), rec.Body.String())
	return m
}

func TestCreateAccount(t *testing.T) {
	s := newStub()
	rec := do(t, s, http.MethodPost, AccountPath,
		`{"name":"Main","description":"d","@type":"BillingAccount","relatedParty":[{"id":"cust-1","role":"Customer","@referredType":"Customer"}]}`)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, AccountPath+"/"+accountID, rec.Header().Get("Location"))
	assert.Equal(t, []string{"cust-1", "Main", "d"}, []string{s.gotCustomer, s.gotName, s.gotDescription})

	m := decodeMap(t, rec)
	assert.Equal(t, accountID, m["id"])
	assert.Equal(t, AccountPath+"/"+accountID, m["href"])
	assert.Equal(t, "active", m["state"])
	assert.Equal(t, "BillingAccount", m["@type"])
	assert.Equal(t, "2026-12-01T10:00:00Z", m["lastModified"])
	party := m["relatedParty"].([]any)[0].(map[string]any)
	assert.Equal(t, "cust-1", party["id"])
	assert.Equal(t, "customer", party["role"])
}

func TestCreateAccountRefusals(t *testing.T) {
	for name, body := range map[string]string{
		"not json":              `nope`,
		"unknown field":         `{"relatedParty":[{"id":"c","role":"customer"}],"balance":1}`,
		"no party":              `{}`,
		"two parties":           `{"relatedParty":[{"id":"c","role":"customer"},{"id":"d","role":"customer"}]}`,
		"party is not customer": `{"relatedParty":[{"id":"c","role":"employee"}]}`,
		"oversized":             `{"name":"` + strings.Repeat("x", 1<<17) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			rec := do(t, newStub(), http.MethodPost, AccountPath, body)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Equal(t, "badRequest", decodeMap(t, rec)["code"])
		})
	}
}

func TestCreateAccountUseCaseFailures(t *testing.T) {
	body := `{"relatedParty":[{"id":"c","role":"customer"}]}`
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"invalid":  {errors.Join(domain.ErrInvalid), http.StatusBadRequest, "badRequest"},
		"exists":   {domain.ErrAccountExists, http.StatusConflict, "accountExists"},
		"erased":   {domain.ErrCustomerErased, http.StatusConflict, "customerErased"},
		"internal": {errors.New("db down"), http.StatusInternalServerError, "internalError"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStub()
			s.err = tc.err
			rec := do(t, s, http.MethodPost, AccountPath, body)
			assert.Equal(t, tc.status, rec.Code)
			assert.Equal(t, tc.code, decodeMap(t, rec)["code"])
		})
	}
}

func TestGetAccount(t *testing.T) {
	rec := do(t, newStub(), http.MethodGet, AccountPath+"/"+accountID, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, accountID, decodeMap(t, rec)["id"])

	s := newStub()
	s.err = domain.ErrNotFound
	rec = do(t, s, http.MethodGet, AccountPath+"/nope", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "notFound", decodeMap(t, rec)["code"])
}

func TestListAccounts(t *testing.T) {
	s := newStub()
	rec := do(t, s, http.MethodGet, AccountPath+"?relatedParty.id=cust-1&offset=2&limit=5", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "1", rec.Header().Get("X-Result-Count"))
	assert.Equal(t, "cust-1", s.gotFilter)
	assert.Equal(t, [2]int{2, 5}, [2]int{s.gotOffset, s.gotLimit})
	var list []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	assert.Len(t, list, 1)

	do(t, s, http.MethodGet, AccountPath, "")
	assert.Equal(t, [2]int{0, defaultLimit}, [2]int{s.gotOffset, s.gotLimit}, "paging defaults")

	for _, q := range []string{"offset=-1", "offset=x", "limit=0", "limit=501", "limit=x"} {
		assert.Equal(t, http.StatusBadRequest, do(t, newStub(), http.MethodGet, AccountPath+"?"+q, "").Code, q)
		assert.Equal(t, http.StatusBadRequest, do(t, newStub(), http.MethodGet, PaymentPath+"?"+q, "").Code, q)
	}

	s.err = errors.New("db down")
	assert.Equal(t, http.StatusInternalServerError, do(t, s, http.MethodGet, AccountPath, "").Code)
}

const captureBody = `{"name":"n","description":"d","@type":"Payment","amount":{"unit":"EUR","value":12.50},` +
	`"account":{"id":"` + accountID + `","@referredType":"BillingAccount"},"paymentMethod":{"id":"pm-1"}}`

func TestCapturePaymentCreates(t *testing.T) {
	s := newStub()
	rec := do(t, s, http.MethodPost, PaymentPath, captureBody, IdempotencyKeyHeader, "key-1")
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, PaymentPath+"/p1", rec.Header().Get("Location"))
	assert.Empty(t, rec.Header().Get(ReplayedHeader))
	assert.Equal(t, domain.CaptureRequest{
		AccountID: accountID, IdempotencyKey: "key-1", Name: "n", Description: "d",
		PaymentMethodID: "pm-1", Currency: "EUR", AmountMinor: 1250,
	}, s.gotRequest)

	m := decodeMap(t, rec)
	assert.Equal(t, "done", m["status"])
	assert.Equal(t, "key-1", m["correlatorId"])
	assert.Equal(t, "ref", m["authorizationCode"])
	assert.Equal(t, "Payment", m["@type"])
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 12.5}, m["amount"])
	assert.Equal(t, m["amount"], m["totalAmount"])
	acc := m["account"].(map[string]any)
	assert.Equal(t, accountID, acc["id"])
	assert.Equal(t, AccountPath+"/"+accountID, acc["href"])
	assert.Equal(t, "pm-1", m["paymentMethod"].(map[string]any)["id"])
	assert.NotContains(t, m, "statusReason")
}

const billID = "6f1c1d1e-0000-4000-8000-000000000001"

// A later payment names the customer bill it pays as a TMF676 paymentItem; the reference is stored
// with the payment and read back as the same paymentItem, so Billing can allocate it.
func TestCapturePaymentNamesTheBillItPays(t *testing.T) {
	s := newStub()
	s.payment.BillID = billID
	body := strings.Replace(captureBody, `"paymentMethod":{"id":"pm-1"}}`,
		`"paymentMethod":{"id":"pm-1"},"paymentItem":[{"item":{"id":"`+billID+`","@referredType":"CustomerBill"}}]}`, 1)
	rec := do(t, s, http.MethodPost, PaymentPath, body, IdempotencyKeyHeader, "key-1")
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, billID, s.gotRequest.BillID)
	items := decodeMap(t, rec)["paymentItem"].([]any)
	require.Len(t, items, 1)
	assert.Equal(t, map[string]any{"id": billID, "href": BillPath + "/" + billID, "@referredType": "CustomerBill"},
		items[0].(map[string]any)["item"])

	// The referred type may be left out; a payment without an item shows none.
	s = newStub()
	body = strings.Replace(captureBody, `"paymentMethod":{"id":"pm-1"}}`, `"paymentMethod":{"id":"pm-1"},"paymentItem":[{"item":{"id":"`+billID+`"}}]}`, 1)
	require.Equal(t, http.StatusCreated, do(t, s, http.MethodPost, PaymentPath, body, IdempotencyKeyHeader, "k").Code)
	assert.Equal(t, billID, s.gotRequest.BillID)
	rec = do(t, newStub(), http.MethodPost, PaymentPath, captureBody, IdempotencyKeyHeader, "k")
	assert.NotContains(t, decodeMap(t, rec), "paymentItem")
}

func TestCapturePaymentRefusesAMalformedPaymentItem(t *testing.T) {
	for name, items := range map[string]string{
		"two items":    `[{"item":{"id":"` + billID + `"}},{"item":{"id":"` + billID + `"}}]`,
		"no item":      `[{}]`,
		"no id":        `[{"item":{"@referredType":"CustomerBill"}}]`,
		"another type": `[{"item":{"id":"` + billID + `","@referredType":"Order"}}]`,
	} {
		t.Run(name, func(t *testing.T) {
			s := newStub()
			body := strings.Replace(captureBody, `"paymentMethod":{"id":"pm-1"}}`, `"paymentMethod":{"id":"pm-1"},"paymentItem":`+items+`}`, 1)
			rec := do(t, s, http.MethodPost, PaymentPath, body, IdempotencyKeyHeader, "key-1")
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Empty(t, s.gotRequest.IdempotencyKey, "the use case was never reached")
		})
	}
}

func TestCapturePaymentReplayIsA200WithTheReplayHeader(t *testing.T) {
	s := newStub()
	s.replayed = true
	rec := do(t, s, http.MethodPost, PaymentPath, captureBody, IdempotencyKeyHeader, "key-1")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "true", rec.Header().Get(ReplayedHeader))
	assert.Empty(t, rec.Header().Get("Location"))
	assert.Equal(t, "p1", decodeMap(t, rec)["id"])
}

func TestCapturePaymentDeclinedCarriesTheReason(t *testing.T) {
	s := newStub()
	s.payment.Status, s.payment.DeclineReason = domain.PaymentDeclined, "amount exceeds the gateway limit"
	rec := do(t, s, http.MethodPost, PaymentPath, captureBody, IdempotencyKeyHeader, "key-1")
	require.Equal(t, http.StatusCreated, rec.Code)
	m := decodeMap(t, rec)
	assert.Equal(t, "declined", m["status"])
	assert.Equal(t, "amount exceeds the gateway limit", m["statusReason"])
}

func TestCapturePaymentAcceptsAStringAmount(t *testing.T) {
	s := newStub()
	body := strings.Replace(captureBody, `"value":12.50`, `"value":"7.05"`, 1)
	require.Equal(t, http.StatusCreated, do(t, s, http.MethodPost, PaymentPath, body, IdempotencyKeyHeader, "k").Code)
	assert.Equal(t, int64(705), s.gotRequest.AmountMinor)
}

func TestCapturePaymentRefusals(t *testing.T) {
	for name, body := range map[string]string{
		"not json":         `nope`,
		"unknown field":    strings.Replace(captureBody, `"name":"n",`, `"name":"n","tip":1,`, 1),
		"no amount":        `{"account":{"id":"a"},"paymentMethod":{"id":"pm"}}`,
		"no account":       `{"amount":{"unit":"EUR","value":1},"paymentMethod":{"id":"pm"}}`,
		"no method":        `{"amount":{"unit":"EUR","value":1},"account":{"id":"a"}}`,
		"no value":         `{"amount":{"unit":"EUR"},"account":{"id":"a"},"paymentMethod":{"id":"pm"}}`,
		"exponent value":   `{"amount":{"unit":"EUR","value":1e2},"account":{"id":"a"},"paymentMethod":{"id":"pm"}}`,
		"fractional cents": `{"amount":{"unit":"EUR","value":1.234},"account":{"id":"a"},"paymentMethod":{"id":"pm"}}`,
		"negative value":   `{"amount":{"unit":"EUR","value":-1},"account":{"id":"a"},"paymentMethod":{"id":"pm"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			s := newStub()
			rec := do(t, s, http.MethodPost, PaymentPath, body, IdempotencyKeyHeader, "key-1")
			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Equal(t, "badRequest", decodeMap(t, rec)["code"])
			assert.Empty(t, s.gotRequest.IdempotencyKey, "the use case was never reached")
		})
	}
}

func TestCapturePaymentUseCaseFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"invalid (also a missing key)": {errors.Join(domain.ErrInvalid), http.StatusBadRequest, "badRequest"},
		"unknown account":              {domain.ErrUnknownAccount, http.StatusUnprocessableEntity, "unknownAccount"},
		"account not active":           {domain.ErrAccountNotActive, http.StatusUnprocessableEntity, "accountNotActive"},
		"key reused":                   {domain.ErrKeyReused, http.StatusUnprocessableEntity, "idempotencyKeyReused"},
		"gateway":                      {errors.New("payment gateway: down"), http.StatusInternalServerError, "internalError"},
		"timed out waiting":            {fmt.Errorf("db payment lock failed: %w", context.DeadlineExceeded), http.StatusServiceUnavailable, "unavailable"},
		"cancelled":                    {context.Canceled, http.StatusServiceUnavailable, "unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStub()
			s.err = tc.err
			rec := do(t, s, http.MethodPost, PaymentPath, captureBody)
			assert.Equal(t, tc.status, rec.Code)
			assert.Equal(t, tc.code, decodeMap(t, rec)["code"])
			assert.Empty(t, s.gotRequest.IdempotencyKey, "a missing header reaches the use case as an empty key")
		})
	}
}

func TestGetAndListPayments(t *testing.T) {
	s := newStub()
	rec := do(t, s, http.MethodGet, PaymentPath+"/p1", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "p1", decodeMap(t, rec)["id"])

	rec = do(t, s, http.MethodGet, PaymentPath+"?account.id="+accountID+"&limit=3", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "1", rec.Header().Get("X-Result-Count"))
	assert.Equal(t, accountID, s.gotFilter)
	assert.Equal(t, 3, s.gotLimit)

	s.err = domain.ErrNotFound
	assert.Equal(t, http.StatusNotFound, do(t, s, http.MethodGet, PaymentPath+"/nope", "").Code)
	s.err = errors.New("db down")
	assert.Equal(t, http.StatusInternalServerError, do(t, s, http.MethodGet, PaymentPath, "").Code)
}

func TestUnknownRoutesAreJSON404(t *testing.T) {
	for _, tc := range [][2]string{{http.MethodGet, "/nope"}, {http.MethodDelete, AccountPath + "/" + accountID}, {http.MethodPatch, PaymentPath + "/p1"}} {
		rec := do(t, newStub(), tc[0], tc[1], "")
		assert.Contains(t, []int{http.StatusNotFound, http.StatusMethodNotAllowed}, rec.Code, tc)
	}
	rec := do(t, newStub(), http.MethodGet, "/nope", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "notFound", decodeMap(t, rec)["code"])
}

type failingWriter struct{ http.ResponseWriter }

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestWriteJSONLogsAnEncodeFailure(t *testing.T) {
	writeJSON(failingWriter{httptest.NewRecorder()}, http.StatusOK, map[string]string{"a": "b"})
}

func TestMoneyIsRenderedExactlyFromMinorUnits(t *testing.T) {
	for minor, want := range map[int64]string{
		0: "0.00", 1: "0.01", 10: "0.10", 99: "0.99", 100: "1.00", 1250: "12.50",
		99999999999: "999999999.99", -250: "-2.50", -1: "-0.01", math.MinInt64: "-92233720368547758.08",
	} {
		assert.Equal(t, want, string(decimalOf(minor)), "%d", minor)
	}

	for minor, want := range map[int64]string{1: `"value":0.01`, 99999999999: `"value":999999999.99`, 1250: `"value":12.50`} {
		s := newStub()
		s.payment.AmountMinor = minor
		for _, target := range []string{PaymentPath + "/p1", PaymentPath} {
			rec := do(t, s, http.MethodGet, target, "")
			require.Equal(t, http.StatusOK, rec.Code)
			assert.Contains(t, rec.Body.String(), `{"unit":"EUR",`+want+`}`, target)
		}
	}
}
