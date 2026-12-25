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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	run     domain.BillRunResult
	get     domain.Bill
	list    []domain.Bill
	err     error
	gotAcct string
	gotPer  string
	gotOff  int
	gotLim  int
}

func (f *fakeSvc) RunBill(_ context.Context, acct, per string) (domain.BillRunResult, error) {
	f.gotAcct, f.gotPer = acct, per
	return f.run, f.err
}
func (f *fakeSvc) GetBill(context.Context, string) (domain.Bill, error) { return f.get, f.err }
func (f *fakeSvc) ListBills(_ context.Context, acct string, off, lim int) ([]domain.Bill, int64, error) {
	f.gotAcct, f.gotOff, f.gotLim = acct, off, lim
	return f.list, 42, f.err
}

func serve(svc *fakeSvc) http.Handler {
	api := http.NewServeMux()
	handler.NewREST(svc).Register(api)
	return api
}

func do(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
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
		Held: []domain.HeldCharge{{ChargeID: "ch9", Reason: domain.HeldTaxRateUnknown}}}}

	rec := do(serve(svc), http.MethodPost, handler.BillRunPath, `{"billingAccount":{"id":"c1"},"period":"2026-12"}`)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, "c1", svc.gotAcct)
	assert.Equal(t, "2026-12", svc.gotPer)
	run := decode[map[string]any](t, rec)
	assert.Equal(t, "created", run["state"])
	assert.Equal(t, "2026-12", run["period"])
	assert.Equal(t, "BillRun", run["@type"])
	assert.Equal(t, []any{map[string]any{"id": "ch9", "reason": "taxRateUnknown"}}, run["heldCharge"])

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

func TestProbes(t *testing.T) {
	up := handler.Probes(func(context.Context) error { return nil })
	down := handler.Probes(func(context.Context) error { return errors.New("db down") })

	assert.Equal(t, http.StatusOK, do(up, http.MethodGet, "/healthz", "").Code)
	for _, p := range []string{"/readyz", "/health"} {
		assert.Equal(t, http.StatusOK, do(up, http.MethodGet, p, "").Code)
		assert.Equal(t, http.StatusServiceUnavailable, do(down, http.MethodGet, p, "").Code)
	}
	assert.Equal(t, http.StatusOK, do(down, http.MethodGet, "/healthz", "").Code, "a database outage must not make the orchestrator kill the pod")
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
