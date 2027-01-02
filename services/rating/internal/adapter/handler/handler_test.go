package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth"
	"tmf/pkg/apiauth/apiauthtest"
	"tmf/pkg/rabbitmq"
	"tmf/services/rating/internal/adapter/handler"
	"tmf/services/rating/internal/core/domain"
	"tmf/services/rating/internal/core/ports"
)

var charged = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

// fakeSvc is a ports.Rating that records what it was asked and answers from its fields.
type fakeSvc struct {
	rated       []domain.OrderEvent
	cancelled   []domain.OrderCancelled
	err         error
	charge      domain.Charge
	calls       int
	gotCustomer string
	gotOffset   int
	gotLimit    int
	total       int64

	usageIn   []domain.UsageRecord
	usageUser any
	usageRes  ports.UsageResult
	usageErr  error

	ratedBy    []string
	ratesIn    map[string]json.Number
	ratedUser  any
	ratedOut   []domain.Charge
	ratedError error
}

func (f *fakeSvc) RateOrderWithTaxRates(ctx context.Context, orderID string, rates map[string]json.Number) ([]domain.Charge, error) {
	f.ratedBy = append(f.ratedBy, orderID)
	f.ratesIn = rates
	f.ratedUser = ctx.Value(rabbitmq.ContextKeyUserID)
	return f.ratedOut, f.ratedError
}

func (f *fakeSvc) RateUsage(ctx context.Context, u domain.UsageRecord) (ports.UsageResult, error) {
	f.usageIn = append(f.usageIn, u)
	f.usageUser = ctx.Value(rabbitmq.ContextKeyUserID)
	return f.usageRes, f.usageErr
}

func (f *fakeSvc) RateOrder(_ context.Context, e domain.OrderEvent) error {
	f.rated = append(f.rated, e)
	return f.err
}
func (f *fakeSvc) ReverseOrder(_ context.Context, e domain.OrderCancelled) error {
	f.cancelled = append(f.cancelled, e)
	return f.err
}
func (f *fakeSvc) GetCharge(context.Context, string) (domain.Charge, error) {
	f.calls++
	return f.charge, f.err
}
func (f *fakeSvc) ListCharges(_ context.Context, c string, offset, limit int) ([]domain.Charge, int64, error) {
	f.calls++
	f.gotCustomer, f.gotOffset, f.gotLimit = c, offset, limit
	return []domain.Charge{f.charge}, f.total, f.err
}

func newSvc() *fakeSvc {
	return &fakeSvc{total: 7, charge: domain.Charge{
		ID: "ch-1", CustomerID: "cust-1", OrderID: "o-1", ItemKey: "i-1", OfferingID: "off-1", Type: "recurring",
		Quantity: 2, UnitAmount: 4999, Net: 9998, TaxRate: "0.2000", Tax: 2000, Gross: 11998, Currency: "EUR", RatedAt: charged,
	}}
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

// operatorToken holds the scope that reads every account: the token get sends.
func operatorToken() string { return token("test-operator", handler.ScopeChargeReadAny) }

func serve(svc *fakeSvc) http.Handler {
	authn, err := apiauth.New(testIssuer.Config())
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	handler.NewREST(svc, authn).Register(mux)
	return mux
}

// get is getAs the operator.
func get(h http.Handler, target string) *httptest.ResponseRecorder {
	return getAs(h, operatorToken(), target)
}

// getAs sends a GET with the bearer token tok (none when empty).
func getAs(h http.Handler, tok, target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestGetCharge_IsATMF678AppliedCustomerBillingRate(t *testing.T) {
	rec := get(serve(newSvc()), handler.ChargePath+"/ch-1")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	assert.JSONEq(t, `{
		"id":"ch-1","href":"/tmf-api/customerBillManagement/v4/appliedCustomerBillingRate/ch-1",
		"type":"recurring","date":"2026-12-25T10:00:00Z","isBilled":false,
		"description":"order o-1 item i-1",
		"taxExcludedAmount":{"unit":"EUR","value":99.98},
		"taxIncludedAmount":{"unit":"EUR","value":119.98},
		"appliedTax":[{"taxRate":0.2000,"taxAmount":{"unit":"EUR","value":20.00}}],
		"billingAccount":{"id":"cust-1","@referredType":"BillingAccount"},
		"characteristic":[{"name":"orderId","value":"o-1"},{"name":"itemId","value":"i-1"},{"name":"offeringId","value":"off-1"},
			{"name":"quantity","value":"2"},{"name":"unitAmount","value":"49.99"}],
		"@type":"AppliedCustomerBillingRate"}`, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"value":20.00`, "amounts keep their two decimals")
}

// billingAccount is a TMF666 BillingAccountRef: the account's own id and href, not the customer id,
// which stays the ownership check's (a customer reads its charge, another customer gets a 404).
func TestGetCharge_NamesTheTMF666BillingAccount(t *testing.T) {
	svc := newSvc()
	svc.charge.AccountID = "acc-1"
	h := serve(svc)
	rec := get(h, handler.ChargePath+"/ch-1")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(),
		`"billingAccount":{"id":"acc-1","href":"/tmf-api/accountManagement/v4/billingAccount/acc-1","@referredType":"BillingAccount"}`)

	assert.Equal(t, http.StatusOK, getAs(h, customerToken("cust-1", handler.ScopeChargeRead), handler.ChargePath+"/ch-1").Code)
	assert.Equal(t, http.StatusNotFound, getAs(h, customerToken("cust-2", handler.ScopeChargeRead), handler.ChargePath+"/ch-1").Code)

	rec = get(h, handler.ChargePath+"?billingAccount.id=cust-1")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"billingAccount":{"id":"acc-1","href":`)
}

func TestMoneyIsADecimalWithTwoDigits(t *testing.T) {
	svc := newSvc()
	svc.charge.Net, svc.charge.Tax, svc.charge.Gross = 5, 105, 110
	body := get(serve(svc), handler.ChargePath+"/x").Body.String()
	assert.Contains(t, body, `"taxExcludedAmount":{"unit":"EUR","value":0.05}`)
	assert.Contains(t, body, `"taxAmount":{"unit":"EUR","value":1.05}`)
	assert.Contains(t, body, `"taxIncludedAmount":{"unit":"EUR","value":1.10}`)
}

func TestListCharges_ByBillingAccount(t *testing.T) {
	svc := newSvc()
	rec := get(serve(svc), handler.ChargePath+"?billingAccount.id=cust-1&offset=1&limit=5")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "7", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, "cust-1", svc.gotCustomer)
	assert.Equal(t, 1, svc.gotOffset)
	assert.Equal(t, 5, svc.gotLimit)
	var out []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Len(t, out, 1)
	assert.Equal(t, "ch-1", out[0]["id"])

	get(serve(svc), handler.ChargePath+"?billingAccount.id=cust-1")
	assert.Equal(t, 0, svc.gotOffset, "defaults")
	assert.Equal(t, 100, svc.gotLimit, "defaults")
	get(serve(svc), handler.ChargePath+"?billingAccount.id=cust-1&limit=500")
	assert.Equal(t, 500, svc.gotLimit)
}

func TestListCharges_RejectsBadPaging(t *testing.T) {
	for _, q := range []string{"offset=-1", "offset=x", "limit=0", "limit=501", "limit=x"} {
		svc := newSvc()
		rec := get(serve(svc), handler.ChargePath+"?billingAccount.id=c&"+q)
		assert.Equal(t, http.StatusBadRequest, rec.Code, q)
		assert.Empty(t, svc.gotCustomer, "the service is not called for "+q)
	}
}

func TestFailuresMapToStatuses(t *testing.T) {
	svc := newSvc()
	svc.err = domain.ErrNotFound
	assert.Equal(t, http.StatusNotFound, get(serve(svc), handler.ChargePath+"/x").Code)
	svc.err = domain.ErrInvalidRequest
	rec := get(serve(svc), handler.ChargePath)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "billingAccount.id")

	svc.err = errors.New("secret database detail")
	for _, path := range []string{handler.ChargePath + "/x", handler.ChargePath + "?billingAccount.id=c"} {
		rec := get(serve(svc), path)
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.NotContains(t, rec.Body.String(), "secret", "the cause is never sent")
	}
}

func TestUnknownPathIsAJSON404(t *testing.T) {
	rec := get(serve(newSvc()), "/nope")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	assert.Equal(t, http.StatusNotFound, get(serve(newSvc()), handler.ChargePath+"/").Code)
}

// brokenWriter fails the body write, so the encode error path logs instead of panicking.
type brokenWriter struct{ header http.Header }

func (b *brokenWriter) Header() http.Header       { return b.header }
func (b *brokenWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }
func (b *brokenWriter) WriteHeader(int)           {}

func TestWriteFailureIsLogged(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(old)

	req := httptest.NewRequest(http.MethodGet, handler.ChargePath+"/ch-1", nil)
	req.Header.Set("Authorization", "Bearer "+operatorToken())
	serve(newSvc()).ServeHTTP(&brokenWriter{header: http.Header{}}, req)

	assert.Contains(t, buf.String(), "failed to write the response")
}

func TestHandleOrderCompleted_DecodesAndRoutes(t *testing.T) {
	svc := newSvc()
	ev := handler.NewEvents(svc)

	require.NoError(t, ev.HandleOrderCompleted(context.Background(),
		[]byte(`{"sagaId":"s","orderId":"o-2","customerId":"c-2","items":[{"id":"i"}]}`)))

	require.Len(t, svc.rated, 1)
	assert.Equal(t, "o-2", svc.rated[0].OrderID)
	assert.Equal(t, "c-2", svc.rated[0].CustomerID)
	assert.JSONEq(t, `[{"id":"i"}]`, string(svc.rated[0].Items))
}

func TestHandleOrderCompleted_PermanentVersusTransientFailures(t *testing.T) {
	svc := newSvc()
	ev := handler.NewEvents(svc)
	ctx := context.Background()

	assert.True(t, rabbitmq.IsPermanent(ev.HandleOrderCompleted(ctx, []byte(`not json`))), "undecodable")
	assert.True(t, rabbitmq.IsPermanent(ev.HandleOrderCompleted(ctx, []byte(`[]`))), "a JSON array is not an event")
	assert.Empty(t, svc.rated)

	svc.err = domain.ErrInvalidEvent
	assert.True(t, rabbitmq.IsPermanent(ev.HandleOrderCompleted(ctx, []byte(`{}`))), "an invalid event is dead-lettered")

	svc.err = errors.New("database down")
	err := ev.HandleOrderCompleted(ctx, []byte(`{}`))
	require.Error(t, err)
	assert.False(t, rabbitmq.IsPermanent(err), "a transient failure is retried")
}

func TestHandleOrderCancelled_DecodesAndRoutes(t *testing.T) {
	svc := newSvc()
	ev := handler.NewEvents(svc)

	require.NoError(t, ev.HandleOrderCancelled(context.Background(),
		[]byte(`{"sagaId":"s","orderId":"o-2","customerId":"c-2","result":"already_cancelled"}`)))

	require.Len(t, svc.cancelled, 1)
	assert.Equal(t, domain.OrderCancelled{OrderID: "o-2", Result: "already_cancelled"}, svc.cancelled[0])
}

func TestHandleOrderCancelled_PermanentVersusTransientFailures(t *testing.T) {
	svc := newSvc()
	ev := handler.NewEvents(svc)
	ctx := context.Background()

	assert.True(t, rabbitmq.IsPermanent(ev.HandleOrderCancelled(ctx, []byte(`not json`))), "undecodable")
	assert.Empty(t, svc.cancelled)

	svc.err = domain.ErrInvalidEvent
	assert.True(t, rabbitmq.IsPermanent(ev.HandleOrderCancelled(ctx, []byte(`{}`))), "an invalid event is dead-lettered")

	svc.err = errors.New("database down")
	err := ev.HandleOrderCancelled(ctx, []byte(`{}`))
	require.Error(t, err)
	assert.False(t, rabbitmq.IsPermanent(err), "a transient failure is retried")
}

// A reversed charge keeps its amounts and says when it was reversed, in the read API and (same
// code path as the created event) in the announcement.
func TestGetCharge_AReversedChargeNamesWhenItWasReversed(t *testing.T) {
	svc := newSvc()
	svc.charge.ReversedAt = charged.Add(time.Hour)
	rec := get(serve(svc), handler.ChargePath+"/ch-1")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `{"name":"reversedAt","value":"2026-12-25T11:00:00Z"}`)
	assert.Contains(t, rec.Body.String(), `"taxIncludedAmount":{"unit":"EUR","value":119.98}`, "the charge is not changed")
}

func TestMiddleware_EchoesTheCorrelationIdAndNeverLogsTheQuery(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	var seen any
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Context().Value(rabbitmq.ContextKeyCorrelationID)
		w.WriteHeader(http.StatusTeapot)
	})
	h := handler.Middleware(next, logger)

	req := httptest.NewRequest(http.MethodGet, "/x?billingAccount.id=cust-secret", nil)
	req.Header.Set(rabbitmq.HeaderCorrelationID, "corr-1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, "corr-1", rec.Header().Get(rabbitmq.HeaderCorrelationID))
	assert.Equal(t, "corr-1", seen)
	assert.Contains(t, buf.String(), `"status":418`)
	assert.NotContains(t, buf.String(), "cust-secret")

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/other", nil))
	assert.NotEmpty(t, rec.Header().Get(rabbitmq.HeaderCorrelationID), "one is generated")

	buf.Reset()
	for _, p := range []string{"/healthz", "/readyz", "/health"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, p, nil))
	}
	assert.Empty(t, buf.String(), "probes are not logged")
}
