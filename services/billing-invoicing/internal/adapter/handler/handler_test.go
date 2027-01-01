package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth"
	"tmf/pkg/apiauth/apiauthtest"
	"tmf/pkg/rabbitmq"
	"tmf/services/billing-invoicing/internal/adapter/handler"
	"tmf/services/billing-invoicing/internal/core/domain"
)

var at = time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)

func bill() domain.Bill {
	return domain.Bill{
		ID: "b1", BillingAccountID: "c1", Period: "2026-12",
		PeriodStart: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), PeriodEnd: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		Currency: "EUR", Net: 11798, Tax: 2205, Gross: 14003, Prepaid: 11998, State: domain.StateNew, BillDate: at,
		Lines: []domain.Line{
			{ChargeID: "ch1", Type: domain.TypeRecurring, Description: "order o1 item i1", OrderID: "o1", ItemID: "i1",
				OfferingID: "off-1", Quantity: 2, Net: 9998, TaxRate: "0.2000", Tax: 2000, Gross: 11998, Prepaid: 11998, RatedAt: at},
			{ChargeID: "ch2", Type: domain.TypeOneTime, Description: "fee", Quantity: 1, Net: 1800, TaxRate: "0.1000", Tax: 5, Gross: 1805, RatedAt: at},
		},
	}
}

type fakeSvc struct {
	run      domain.BillRunResult
	get      domain.Bill
	list     []domain.Bill
	credit   domain.CreditNote
	credits  []domain.CreditNote
	err      error
	gotEvent domain.TerminationEvent
	gotOrder domain.OrderCompletedEvent
	alloc    domain.AllocationResult
	gotAcct  string
	gotPer   string
	gotOff   int
	gotLim   int
	calls    int
	gotUser  any
}

// saw records that the use case was reached and the audit user of its context.
func (f *fakeSvc) saw(ctx context.Context) {
	f.calls++
	f.gotUser = ctx.Value(rabbitmq.ContextKeyUserID)
}

func (f *fakeSvc) RunBill(ctx context.Context, acct, per string) (domain.BillRunResult, error) {
	f.saw(ctx)
	f.gotAcct, f.gotPer = acct, per
	return f.run, f.err
}
func (f *fakeSvc) OrderCompleted(_ context.Context, e domain.OrderCompletedEvent) error {
	f.gotOrder = e
	return f.err
}
func (f *fakeSvc) AllocatePayments(ctx context.Context, acct string) (domain.AllocationResult, error) {
	f.saw(ctx)
	f.gotAcct = acct
	return f.alloc, f.err
}
func (f *fakeSvc) ProductsTerminated(_ context.Context, e domain.TerminationEvent) error {
	f.gotEvent = e
	return f.err
}
func (f *fakeSvc) GetBill(ctx context.Context, _ string) (domain.Bill, error) {
	f.saw(ctx)
	return f.get, f.err
}
func (f *fakeSvc) ListBills(ctx context.Context, acct string, off, lim int) ([]domain.Bill, int64, error) {
	f.saw(ctx)
	f.gotAcct, f.gotOff, f.gotLim = acct, off, lim
	return f.list, 42, f.err
}

func (f *fakeSvc) GetCreditNote(ctx context.Context, _ string) (domain.CreditNote, error) {
	f.saw(ctx)
	return f.credit, f.err
}
func (f *fakeSvc) ListCreditNotes(ctx context.Context, acct string, off, lim int) ([]domain.CreditNote, int64, error) {
	f.saw(ctx)
	f.gotAcct, f.gotOff, f.gotLim = acct, off, lim
	return f.credits, 5, f.err
}

func creditNote() domain.CreditNote {
	return domain.CreditNote{
		ID: "cn-1", BillingAccountID: "c1", ChargeID: "ch1", OrderID: "o1", ItemID: "i1", OfferingID: "off-1", TerminationOrderID: "term-1",
		Description: "Credit for 20 of 31 unused days", Currency: "EUR", TerminatedAt: at.Add(240 * time.Hour),
		PeriodStart: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), PeriodEnd: time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC),
		DaysInPeriod: 31, UnusedDays: 20, TaxRate: "0.2000", Net: 6450, Tax: 1290, Gross: 7740, ChargeGross: 11998,
		State: domain.CreditIssued, IssuedAt: at.Add(250 * time.Hour),
	}
}

// testIssuer is the token issuer the handlers under test trust, started by TestMain.
var testIssuer *apiauthtest.Issuer

func TestMain(m *testing.M) {
	var stop func()
	testIssuer, stop = apiauthtest.Start()
	code := m.Run()
	stop()
	os.Exit(code)
}

// token mints a token of the test issuer for a caller without a customer.
func token(sub string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: sub, Scopes: scopes})
}

// customerToken mints the token of customer: the customer claim and the given scopes.
func customerToken(customer string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: "auth0|" + customer, Scopes: scopes, Customer: customer})
}

// operatorToken holds every scope the API checks: the token do sends.
func operatorToken() string {
	return token("test-operator", handler.ScopeBillReadAny, handler.ScopeBillRunCreateAny)
}

func serve(svc *fakeSvc) http.Handler {
	authn, err := apiauth.New(testIssuer.Config())
	if err != nil {
		panic(err)
	}
	api := http.NewServeMux()
	handler.NewREST(svc, authn).Register(api)
	return api
}

// do is doAs the operator.
func do(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	return doAs(h, operatorToken(), method, path, body)
}

// doAs sends the request with the bearer token tok (none when empty), and a forged X-User-ID.
func doAs(h http.Handler, tok, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set("X-User-ID", "mallory")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &v), rec.Body.String())
	return v
}

func TestRunBill_CreatedAnswers201WithTheBillAndItsVATLines(t *testing.T) {
	svc := &fakeSvc{run: domain.BillRunResult{Period: "2026-12", State: domain.RunCreated, Bills: []domain.Bill{bill()},
		Held:       []domain.HeldCharge{{ChargeID: "ch9", Reason: domain.HeldTaxRateUnknown}},
		WrittenOff: []domain.WriteOff{{BillID: "b1", PaymentID: "pay-1", OrderID: "o1", Currency: "EUR", Amount: 2}}}}

	rec := do(serve(svc), http.MethodPost, handler.BillRunPath, `{"billingAccount":{"id":"c1"},"period":"2026-12"}`)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, "c1", svc.gotAcct)
	assert.Equal(t, "2026-12", svc.gotPer)
	run := decode[map[string]any](t, rec)
	assert.Equal(t, "created", run["state"])
	assert.Equal(t, "2026-12", run["period"])
	assert.Equal(t, "BillRun", run["@type"])
	assert.Equal(t, []any{map[string]any{"id": "ch9", "reason": "taxRateUnknown"}}, run["heldCharge"])
	assert.Equal(t, []any{map[string]any{
		"bill": map[string]any{"id": "b1", "@referredType": "CustomerBill"}, "payment": map[string]any{"id": "pay-1", "@referredType": "Payment"},
		"orderId": "o1", "amount": map[string]any{"unit": "EUR", "value": 0.02},
	}}, run["writtenOff"], "the cents a bill wrote off as checkout rounding are reported")

	b := run["customerBill"].([]any)[0].(map[string]any)
	assert.Equal(t, "CustomerBill", b["@type"])
	assert.Equal(t, "/tmf-api/customerBillManagement/v4/customerBill/b1", b["href"])
	assert.Equal(t, map[string]any{"id": "c1", "@referredType": "BillingAccount"}, b["billingAccount"])
	assert.Equal(t, "new", b["state"])
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 117.98}, b["taxExcludedAmount"])
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 140.03}, b["taxIncludedAmount"])
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 20.05}, b["amountDue"], "the recurring gross was paid at checkout")
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 20.05}, b["remainingAmount"])
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 119.98}, b["paidAtCheckoutAmount"])
	assert.Equal(t, map[string]any{"startDateTime": "2026-12-01T00:00:00Z", "endDateTime": "2027-01-01T00:00:00Z"}, b["billingPeriod"])
	assert.Equal(t, []any{
		map[string]any{"taxCategory": "VAT", "taxRate": 0.1, "taxAmount": map[string]any{"unit": "EUR", "value": 0.05},
			"taxableAmount": map[string]any{"unit": "EUR", "value": 18.0}},
		map[string]any{"taxCategory": "VAT", "taxRate": 0.2, "taxAmount": map[string]any{"unit": "EUR", "value": 20.0},
			"taxableAmount": map[string]any{"unit": "EUR", "value": 99.98}},
	}, b["taxItem"])

	lines := b["appliedCustomerBillingRate"].([]any)
	require.Len(t, lines, 2)
	l := lines[1].(map[string]any)
	assert.Equal(t, "oneTime", l["type"], "the one-time fee is a line of its own")
	assert.Equal(t, true, l["isBilled"])
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 18.0}, l["taxExcludedAmount"])
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 18.05}, l["taxIncludedAmount"])
	assert.Equal(t, []any{map[string]any{"taxRate": 0.1, "taxAmount": map[string]any{"unit": "EUR", "value": 0.05}}}, l["appliedTax"])
	assert.Equal(t, "ch2", l["id"])
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 0.0}, l["paidAtCheckoutAmount"], "the one-time fee is not prepaid")
	rec1 := lines[0].(map[string]any)
	assert.Equal(t, "recurring", rec1["type"])
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 119.98}, rec1["paidAtCheckoutAmount"], "the recurring line shows it was paid at checkout")
}

func TestRunBill_OtherOutcomesAnswer200(t *testing.T) {
	for _, state := range []string{domain.RunAlreadyBilled, domain.RunNothingToBill} {
		rec := do(serve(&fakeSvc{run: domain.BillRunResult{Period: "2026-12", State: state}}), http.MethodPost, handler.BillRunPath,
			`{"billingAccount":{"id":"c1"}}`)
		require.Equal(t, http.StatusOK, rec.Code)
		run := decode[map[string]any](t, rec)
		assert.Equal(t, state, run["state"])
		assert.Equal(t, []any{}, run["customerBill"], "an empty list, not null")
		assert.Equal(t, []any{}, run["heldCharge"])
		assert.Equal(t, []any{}, run["writtenOff"])
	}
}

func TestRunBill_Failures(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		err  error
		want int
	}{
		"not json":        {`nope`, nil, http.StatusBadRequest},
		"unknown field":   {`{"billingAccount":{"id":"c1"},"x":1}`, nil, http.StatusBadRequest},
		"too long":        {`{"billingAccount":{"id":"` + strings.Repeat("a", 5000) + `"}}`, nil, http.StatusBadRequest},
		"invalid request": {`{}`, domain.ErrInvalidRequest, http.StatusBadRequest},
		"rating down":     {`{"billingAccount":{"id":"c1"}}`, domain.ErrChargesUnavailable, http.StatusBadGateway},
		"payments down":   {`{"billingAccount":{"id":"c1"}}`, domain.ErrPaymentsUnavailable, http.StatusBadGateway},
		"other":           {`{"billingAccount":{"id":"c1"}}`, errors.New("db down"), http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			rec := do(serve(&fakeSvc{err: tc.err}), http.MethodPost, handler.BillRunPath, tc.body)
			assert.Equal(t, tc.want, rec.Code)
			assert.NotContains(t, rec.Body.String(), "db down", "an internal cause never reaches the client")
			assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
		})
	}
}

func TestListAndGetBills(t *testing.T) {
	svc := &fakeSvc{list: []domain.Bill{bill()}, get: bill()}
	h := serve(svc)

	rec := do(h, http.MethodGet, handler.BillPath+"?billingAccount.id=c1&offset=5&limit=7", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "42", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, "c1", svc.gotAcct)
	assert.Equal(t, 5, svc.gotOff)
	assert.Equal(t, 7, svc.gotLim)
	assert.Len(t, decode[[]map[string]any](t, rec), 1)

	do(h, http.MethodGet, handler.BillPath+"?billingAccount.id=c1", "")
	assert.Equal(t, 100, svc.gotLim, "the default page size")

	rec = do(h, http.MethodGet, handler.BillPath+"/b1", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "b1", decode[map[string]any](t, rec)["id"])

	for _, q := range []string{"offset=-1", "offset=x", "limit=0", "limit=501", "limit=x"} {
		assert.Equal(t, http.StatusBadRequest, do(h, http.MethodGet, handler.BillPath+"?billingAccount.id=c1&"+q, "").Code, q)
	}
}

func TestReadFailures(t *testing.T) {
	assert.Equal(t, http.StatusBadRequest, do(serve(&fakeSvc{err: domain.ErrInvalidRequest}), http.MethodGet, handler.BillPath, "").Code)
	assert.Equal(t, http.StatusNotFound, do(serve(&fakeSvc{err: domain.ErrNotFound}), http.MethodGet, handler.BillPath+"/x", "").Code)
	assert.Equal(t, http.StatusInternalServerError, do(serve(&fakeSvc{err: errors.New("boom")}), http.MethodGet, handler.BillPath+"?billingAccount.id=c1", "").Code)
	assert.Equal(t, http.StatusNotFound, do(serve(&fakeSvc{}), http.MethodGet, "/tmf-api/other", "").Code)
	assert.Equal(t, http.StatusNotFound, do(serve(&fakeSvc{}), http.MethodDelete, handler.BillPath+"/b1", "").Code)
}

func TestMiddleware_EchoesAndGeneratesTheCorrelationIDAndLogsWithoutTheQuery(t *testing.T) {
	var logs bytes.Buffer
	var seen any
	h := handler.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Context().Value(rabbitmq.ContextKeyCorrelationID)
		w.WriteHeader(http.StatusTeapot)
	}), slog.New(slog.NewJSONHandler(&logs, nil)))

	req := httptest.NewRequest(http.MethodGet, "/tmf-api/x?billingAccount.id=secret", nil)
	req.Header.Set(rabbitmq.HeaderCorrelationID, "corr-9")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assert.Equal(t, "corr-9", rec.Header().Get(rabbitmq.HeaderCorrelationID))
	assert.Equal(t, "corr-9", seen)
	assert.Contains(t, logs.String(), `"status":418`)
	assert.NotContains(t, logs.String(), "secret")

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tmf-api/x", nil))
	assert.NotEmpty(t, rec.Header().Get(rabbitmq.HeaderCorrelationID), "one is generated")

	logs.Reset()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Empty(t, logs.String(), "probes are not logged")
}

type failingWriter struct{ http.ResponseWriter }

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestWriteJSON_ALostClientIsLoggedNotPanicked(t *testing.T) {
	h := serve(&fakeSvc{get: bill()})
	req := httptest.NewRequest(http.MethodGet, handler.BillPath+"/b1", nil)
	assert.NotPanics(t, func() { h.ServeHTTP(failingWriter{httptest.NewRecorder()}, req) })
}

func TestABillShowsTheAccountCreditItCarriedAndTheCreditBalanceItLeaves(t *testing.T) {
	taken := bill()
	taken.CarriedCredit, taken.CarriedFrom = 1000, []string{"b0"}
	left := bill()
	left.ID, left.Gross, left.Prepaid, left.CarriedTo = "b0", 0, 7740, "b1"
	left.Net, left.Tax, left.Lines = 0, 0, nil

	got := decode[map[string]any](t, do(serve(&fakeSvc{get: taken}), http.MethodGet, handler.BillPath+"/b1", ""))
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 10.0}, got["carriedCreditAmount"])
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 0.0}, got["creditBalance"], "it still asks money")
	assert.Equal(t, []any{map[string]any{"id": "b0", "href": "/tmf-api/customerBillManagement/v4/customerBill/b0", "@referredType": "CustomerBill"}}, got["carriedFrom"])
	assert.NotContains(t, got, "carriedTo")

	got = decode[map[string]any](t, do(serve(&fakeSvc{get: left}), http.MethodGet, handler.BillPath+"/b0", ""))
	assert.Equal(t, map[string]any{"unit": "EUR", "value": -77.4}, got["amountDue"])
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 77.4}, got["creditBalance"], "what the customer is owed, kept as account credit")
	assert.Equal(t, []any{}, got["carriedFrom"])
	assert.Equal(t, map[string]any{"id": "b1", "href": "/tmf-api/customerBillManagement/v4/customerBill/b1", "@referredType": "CustomerBill"}, got["carriedTo"])
}

func TestAnEmptyOrNegativeAmountIsADecimalWithSign(t *testing.T) {
	b := bill()
	b.Lines = []domain.Line{{CreditNoteID: "cn-1", Type: domain.TypeCredit, Description: "credit", OrderID: "o1", ItemID: "i1", Quantity: 1,
		Net: -6450, TaxRate: "0.2000", Tax: -1290, Gross: -7740, RatedAt: at}}
	b.Net, b.Tax, b.Gross, b.Prepaid = -6450, -1290, -7740, 0
	svc := &fakeSvc{get: b}

	rec := do(serve(svc), http.MethodGet, handler.BillPath+"/b1", "")

	require.Equal(t, http.StatusOK, rec.Code)
	got := decode[map[string]any](t, rec)
	assert.Equal(t, map[string]any{"unit": "EUR", "value": -77.4}, got["amountDue"], "a negative balance is shown, with its sign")
	line := got["appliedCustomerBillingRate"].([]any)[0].(map[string]any)
	assert.Equal(t, "cn-1", line["id"], "the id of a credit line is the credit note's")
	assert.Equal(t, "credit", line["type"])
	assert.Equal(t, map[string]any{"unit": "EUR", "value": -64.5}, line["taxExcludedAmount"])
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 0.0}, line["paidAtCheckoutAmount"])
	assert.Equal(t, []any{map[string]any{"taxRate": 0.2, "taxAmount": map[string]any{"unit": "EUR", "value": -12.9}}}, line["appliedTax"])
	assert.Equal(t, []any{map[string]any{"taxCategory": "VAT", "taxRate": 0.2, "taxAmount": map[string]any{"unit": "EUR", "value": -12.9},
		"taxableAmount": map[string]any{"unit": "EUR", "value": -64.5}}}, got["taxItem"], "the VAT summary is reversed")
}

func TestGetCreditNote_ShowsTheCreditAndHowItWasWorkedOut(t *testing.T) {
	c := creditNote()
	c.OriginalBillID, c.AppliedBillID, c.State = "b0", "b1", domain.CreditApplied
	rec := do(serve(&fakeSvc{credit: c}), http.MethodGet, handler.CreditNotePath+"/cn-1", "")

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	got := decode[map[string]any](t, rec)
	assert.Equal(t, "CreditNote", got["@type"])
	assert.Equal(t, "/tmf-api/customerBillManagement/v4/creditNote/cn-1", got["href"])
	assert.Equal(t, "applied", got["state"])
	assert.Equal(t, map[string]any{"id": "ch1", "@referredType": "AppliedCustomerBillingRate"}, got["originalCharge"])
	assert.Equal(t, map[string]any{"id": "b0", "href": "/tmf-api/customerBillManagement/v4/customerBill/b0", "@referredType": "CustomerBill"}, got["originalBill"])
	assert.Equal(t, map[string]any{"id": "b1", "href": "/tmf-api/customerBillManagement/v4/customerBill/b1", "@referredType": "CustomerBill"}, got["appliedBill"])
	assert.Equal(t, map[string]any{"startDateTime": "2026-12-10T00:00:00Z", "endDateTime": "2027-01-10T00:00:00Z"}, got["creditedPeriod"])
	assert.Equal(t, map[string]any{"daysInPeriod": 31.0, "unusedDays": 20.0, "terminatedAt": "2026-12-20T08:00:00Z",
		"chargeTaxIncludedAmount": map[string]any{"unit": "EUR", "value": 119.98}}, got["proRata"])
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 64.5}, got["taxExcludedAmount"], "the credited amounts are positive")
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 77.4}, got["taxIncludedAmount"])
	assert.Equal(t, []any{map[string]any{"taxRate": 0.2, "taxAmount": map[string]any{"unit": "EUR", "value": 12.9}}}, got["appliedTax"],
		"VAT at the rate of the credited charge")
}

func TestGetCreditNote_AnIssuedOneOfAnUnbilledChargeHasNoBills(t *testing.T) {
	rec := do(serve(&fakeSvc{credit: creditNote()}), http.MethodGet, handler.CreditNotePath+"/cn-1", "")

	got := decode[map[string]any](t, rec)
	assert.NotContains(t, got, "originalBill")
	assert.NotContains(t, got, "appliedBill")
}

func TestListCreditNotes(t *testing.T) {
	svc := &fakeSvc{credits: []domain.CreditNote{creditNote()}}

	rec := do(serve(svc), http.MethodGet, handler.CreditNotePath+"?billingAccount.id=c1&offset=2&limit=5", "")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "5", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, "c1", svc.gotAcct)
	assert.Equal(t, 2, svc.gotOff)
	assert.Equal(t, 5, svc.gotLim)
	assert.Len(t, decode[[]map[string]any](t, rec), 1)
	assert.Equal(t, http.StatusBadRequest, do(serve(svc), http.MethodGet, handler.CreditNotePath+"?limit=0", "").Code)
}

func TestCreditNoteFailuresAreMapped(t *testing.T) {
	assert.Equal(t, http.StatusNotFound, do(serve(&fakeSvc{err: domain.ErrNotFound}), http.MethodGet, handler.CreditNotePath+"/x", "").Code)
	assert.Equal(t, http.StatusBadRequest, do(serve(&fakeSvc{err: domain.ErrInvalidRequest}), http.MethodGet, handler.CreditNotePath, "").Code)
}

// The bill shows how it was paid: what checkout paid, what later payments paid, and the payments
// that did (TMF678 CustomerBill.payment), with the cent the checkout allocation rounded.
func TestABillShowsThePaymentsAllocatedToIt(t *testing.T) {
	b := bill()
	b.Prepaid, b.Paid, b.State = 11997, 500, domain.StatePartiallyPaid
	b.Lines[0].Prepaid = 11998
	b.Allocations = []domain.Allocation{
		{PaymentID: "pay-1", BillID: "b1", Kind: domain.AllocCheckout, OrderID: "o1", Amount: 11997, Rounding: 1, AllocatedAt: at},
		{PaymentID: "pay-2", BillID: "b1", Kind: domain.AllocBill, Amount: 500, AllocatedAt: at.Add(time.Hour)},
	}

	got := decode[map[string]any](t, do(serve(&fakeSvc{get: b}), http.MethodGet, handler.BillPath+"/b1", ""))

	assert.Equal(t, "partiallyPaid", got["state"])
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 5.0}, got["paidAmount"], "what later payments paid")
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 119.97}, got["paidAtCheckoutAmount"])
	assert.Equal(t, map[string]any{"unit": "EUR", "value": 15.06}, got["amountDue"], "gross 140.03 less 119.97 less 5.00")
	assert.Equal(t, []any{
		map[string]any{"id": "pay-1", "href": "/tmf-api/paymentManagement/v4/payment/pay-1", "@referredType": "Payment", "kind": "checkout",
			"orderId": "o1", "allocatedAmount": map[string]any{"unit": "EUR", "value": 119.97}, "roundingAmount": map[string]any{"unit": "EUR", "value": 0.01},
			"allocatedAt": "2026-12-10T08:00:00Z"},
		map[string]any{"id": "pay-2", "href": "/tmf-api/paymentManagement/v4/payment/pay-2", "@referredType": "Payment", "kind": "bill",
			"allocatedAmount": map[string]any{"unit": "EUR", "value": 5.0}, "roundingAmount": map[string]any{"unit": "EUR", "value": 0.0},
			"allocatedAt": "2026-12-10T09:00:00Z"},
	}, got["payment"])
	assert.Equal(t, []any{}, decode[map[string]any](t, do(serve(&fakeSvc{get: bill()}), http.MethodGet, handler.BillPath+"/b1", ""))["payment"], "an empty list, not null")
}

func TestABillShowsHowItsCollectionWent(t *testing.T) {
	read := func(c *domain.Collection) map[string]any {
		b := bill()
		b.Collection = c
		return decode[map[string]any](t, do(serve(&fakeSvc{get: b}), http.MethodGet, handler.BillPath+"/b1", ""))
	}
	assert.NotContains(t, read(nil), "collection", "a bill read without it shows none")

	got := read(&domain.Collection{BillID: "b1", State: domain.CollectionPending, Attempts: 0, UpdatedAt: at})
	assert.Equal(t, map[string]any{"state": "pending", "attempts": 0.0, "lastUpdate": "2026-12-10T08:00:00Z"}, got["collection"],
		"before the first attempt there is no amount, payment or failure")

	got = read(&domain.Collection{BillID: "b1", State: domain.CollectionCollected, Attempts: 2, Amount: 1805, PaymentID: "pay-9", UpdatedAt: at.Add(time.Hour), LastError: "secret internals"})
	assert.Equal(t, map[string]any{
		"state": "collected", "attempts": 2.0, "amount": map[string]any{"unit": "EUR", "value": 18.05},
		"payment":    map[string]any{"id": "pay-9", "href": "/tmf-api/paymentManagement/v4/payment/pay-9", "@referredType": "Payment"},
		"lastUpdate": "2026-12-10T09:00:00Z",
	}, got["collection"], "the transient error text is for the logs, never the API")

	got = read(&domain.Collection{BillID: "b1", State: domain.CollectionFailed, Attempts: 1, Amount: 1805, FailureReason: "PaymentMethodDeclined", UpdatedAt: at})
	assert.Equal(t, "failed", got["collection"].(map[string]any)["state"])
	assert.Equal(t, "PaymentMethodDeclined", got["collection"].(map[string]any)["failureReason"], "a failed collection is recorded on the bill")
}

func TestABillShowsItsOverdueRecordAndKeepsTheTMF678State(t *testing.T) {
	read := func(d *domain.DunningRecord) map[string]any {
		b := bill()
		b.Dunning = d
		return decode[map[string]any](t, do(serve(&fakeSvc{get: b}), http.MethodGet, handler.BillPath+"/b1", ""))
	}
	assert.NotContains(t, read(nil), "dunning", "a bill that never was overdue shows none")

	got := read(&domain.DunningRecord{State: domain.DunningOverdue, OverdueAt: at})
	assert.Equal(t, map[string]any{"state": "overdue", "overdueSince": "2026-12-10T08:00:00Z", "remindersSent": 0.0}, got["dunning"],
		"no reminder, suspension or resolution is shown before it happened")
	assert.Equal(t, bill().State, got["state"], "CustomerBill.state stays a TMF678 value: TMF678 has no overdue state")

	got = read(&domain.DunningRecord{State: domain.DunningResolved, OverdueAt: at, RemindersSent: 2, LastReminderAt: at.Add(time.Hour),
		SuspensionRequestedAt: at.Add(2 * time.Hour), ResolvedAt: at.Add(3 * time.Hour)})
	assert.Equal(t, map[string]any{
		"state": "resolved", "overdueSince": "2026-12-10T08:00:00Z", "remindersSent": 2.0, "lastReminderAt": "2026-12-10T09:00:00Z",
		"suspensionRequestedAt": "2026-12-10T10:00:00Z", "resolvedAt": "2026-12-10T11:00:00Z",
	}, got["dunning"])
}

func TestABillShowsItsPaymentDueDateFromThePaymentTerms(t *testing.T) {
	// TMF678 CustomerBill.paymentDueDate: the bill date plus the payment terms, the date after which
	// (and the grace) the dunning calls the bill overdue.
	read := func(h http.Handler) map[string]any {
		return decode[map[string]any](t, do(h, http.MethodGet, handler.BillPath+"/b1", ""))
	}
	assert.Equal(t, "2026-12-24T08:00:00Z", read(serve(&fakeSvc{get: bill()}))["paymentDueDate"], "the default terms are 14 days")

	authn, err := apiauth.New(testIssuer.Config())
	require.NoError(t, err)
	api := http.NewServeMux()
	policy := domain.DefaultDunningPolicy()
	policy.PaymentTermsDays = 30
	handler.NewREST(&fakeSvc{get: bill(), run: domain.BillRunResult{Period: "2026-12", State: domain.RunCreated, Bills: []domain.Bill{bill()}}}, authn).
		WithPaymentTerms(policy).Register(api)
	assert.Equal(t, "2027-01-09T08:00:00Z", read(api)["paymentDueDate"], "the terms of the dunning policy")
	run := decode[map[string]any](t, do(api, http.MethodPost, handler.BillRunPath, `{"billingAccount":{"id":"c1"},"period":"2026-12"}`))
	assert.Equal(t, "2027-01-09T08:00:00Z", run["customerBill"].([]any)[0].(map[string]any)["paymentDueDate"], "a bill the run just made shows it too")
}

func TestPaymentAllocation_AnOperatorAllocatesTheLaterPaymentsOfAnAccount(t *testing.T) {
	svc := &fakeSvc{alloc: domain.AllocationResult{
		Allocated: []domain.Allocation{{PaymentID: "p1", BillID: "b1", Kind: domain.AllocBill, Amount: 700, AllocatedAt: at}},
		Skipped:   []domain.Skipped{{PaymentID: "p2", Reason: domain.SkippedBillNotFound}},
		Reversed:  []domain.Allocation{{PaymentID: "p3", BillID: "b2", Kind: domain.AllocBill, Currency: "EUR", Amount: 250, ReversedAt: at, ReversedStatus: domain.PaymentRefunded}},
	}}

	rec := doAs(serve(svc), token("auth0|op", handler.ScopeBillRunCreateAny), http.MethodPost, handler.PaymentAllocationPath, `{"billingAccount":{"id":"c1"}}`)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "c1", svc.gotAcct)
	assert.Equal(t, "auth0|op", svc.gotUser, "the audit user is the token subject")
	got := decode[map[string]any](t, rec)
	assert.Equal(t, "PaymentAllocation", got["@type"])
	assert.Equal(t, map[string]any{"id": "c1", "@referredType": "BillingAccount"}, got["billingAccount"])
	assert.Equal(t, []any{map[string]any{
		"payment": map[string]any{"id": "p1", "href": "/tmf-api/paymentManagement/v4/payment/p1", "@referredType": "Payment"},
		"bill":    map[string]any{"id": "b1", "href": "/tmf-api/customerBillManagement/v4/customerBill/b1", "@referredType": "CustomerBill"},
		"amount":  map[string]any{"unit": "", "value": 7.0},
	}}, got["allocated"])
	assert.Equal(t, []any{map[string]any{"paymentId": "p2", "reason": "billNotFound"}}, got["skipped"])
	assert.Equal(t, []any{map[string]any{
		"payment": map[string]any{"id": "p3", "href": "/tmf-api/paymentManagement/v4/payment/p3", "@referredType": "Payment"},
		"bill":    map[string]any{"id": "b2", "href": "/tmf-api/customerBillManagement/v4/customerBill/b2", "@referredType": "CustomerBill"},
		"amount":  map[string]any{"unit": "EUR", "value": 2.5},
		"status":  "refunded",
	}}, got["reversed"])

	empty := decode[map[string]any](t, doAs(serve(&fakeSvc{}), operatorToken(), http.MethodPost, handler.PaymentAllocationPath, `{"billingAccount":{"id":"c1"}}`))
	assert.Equal(t, []any{}, empty["allocated"])
	assert.Equal(t, []any{}, empty["skipped"])
	assert.Equal(t, []any{}, empty["reversed"])
}

func TestPaymentAllocation_Failures(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		err  error
		want int
	}{
		"not json":        {`nope`, nil, http.StatusBadRequest},
		"unknown field":   {`{"billingAccount":{"id":"c1"},"x":1}`, nil, http.StatusBadRequest},
		"a period":        {`{"billingAccount":{"id":"c1"},"period":"2026-12"}`, nil, http.StatusBadRequest},
		"invalid request": {`{}`, domain.ErrInvalidRequest, http.StatusBadRequest},
		"payments down":   {`{"billingAccount":{"id":"c1"}}`, domain.ErrPaymentsUnavailable, http.StatusBadGateway},
		"other":           {`{"billingAccount":{"id":"c1"}}`, errors.New("db down"), http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			rec := doAs(serve(&fakeSvc{err: tc.err}), operatorToken(), http.MethodPost, handler.PaymentAllocationPath, tc.body)
			assert.Equal(t, tc.want, rec.Code)
			assert.NotContains(t, rec.Body.String(), "db down")
		})
	}
}
