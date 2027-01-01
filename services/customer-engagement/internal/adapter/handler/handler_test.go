package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"tmf/services/customer-engagement/internal/adapter/handler"
	"tmf/services/customer-engagement/internal/core/domain"
)

type fakeSvc struct {
	created, completed, held, cancelled, reviewed []domain.OrderEvent
	bills                                         []domain.BillEvent
	booked, visited                               []domain.AppointmentEvent
	err                                           error
	messages                                      []domain.Message
	accounts                                      []domain.LoyaltyAccount
	txs                                           []domain.Transaction
	gotCustomer                                   string
	gotOffset, gotLim                             int
	// gotCalls counts the read calls that reached the use case.
	gotCalls int
	// resent is what Resend was asked for, resendUser the audit user of its context.
	resent, resendUser string
	resendOut          domain.Message

	// dead-letter side: what the hook handed on, what the list and replay answer.
	dlEvent              domain.OrderEvent
	dlCause, dlErr       error
	dlCalls              int
	deadLetters          []domain.DeadLetter
	listFilter           [2]string
	replayed, replayUser string
	replayOut            domain.Replay
}

func (f *fakeSvc) Resend(ctx context.Context, id string) (domain.Message, error) {
	f.gotCalls++
	f.resent = id
	f.resendUser, _ = ctx.Value(rabbitmq.ContextKeyUserID).(string)
	return f.resendOut, f.err
}

func (f *fakeSvc) RecordDeadLetter(_ context.Context, e domain.OrderEvent, cause error) error {
	f.dlEvent, f.dlCause = e, cause
	f.dlCalls++
	return f.dlErr
}

func (f *fakeSvc) ListDeadLetters(_ context.Context, state, reason string, offset, limit int) ([]domain.DeadLetter, int64, error) {
	f.gotCalls++
	f.listFilter, f.gotOffset, f.gotLim = [2]string{state, reason}, offset, limit
	return f.deadLetters, int64(len(f.deadLetters)), f.err
}

func (f *fakeSvc) ReplayCompleted(ctx context.Context, orderID string) (domain.Replay, error) {
	f.gotCalls++
	f.replayed = orderID
	f.replayUser, _ = ctx.Value(rabbitmq.ContextKeyUserID).(string)
	return f.replayOut, f.err
}

func (f *fakeSvc) OrderCreated(_ context.Context, e domain.OrderEvent) error {
	f.created = append(f.created, e)
	return f.err
}

func (f *fakeSvc) OrderCompleted(_ context.Context, e domain.OrderEvent) error {
	f.completed = append(f.completed, e)
	return f.err
}

func (f *fakeSvc) OrderHeld(_ context.Context, e domain.OrderEvent) error {
	f.held = append(f.held, e)
	return f.err
}

func (f *fakeSvc) OrderCancelled(_ context.Context, e domain.OrderEvent) error {
	f.cancelled = append(f.cancelled, e)
	return f.err
}

func (f *fakeSvc) OrderReviewed(_ context.Context, e domain.OrderEvent) error {
	f.reviewed = append(f.reviewed, e)
	return f.err
}

func (f *fakeSvc) BillIssued(_ context.Context, e domain.BillEvent) error {
	f.bills = append(f.bills, e)
	return f.err
}

func (f *fakeSvc) AppointmentBooked(_ context.Context, e domain.AppointmentEvent) error {
	f.booked = append(f.booked, e)
	return f.err
}

func (f *fakeSvc) AppointmentCompleted(_ context.Context, e domain.AppointmentEvent) error {
	f.visited = append(f.visited, e)
	return f.err
}

func (f *fakeSvc) GetMessage(context.Context, string) (domain.Message, error) {
	f.gotCalls++
	if f.err != nil {
		return domain.Message{}, f.err
	}
	return f.messages[0], nil
}

func (f *fakeSvc) ListMessages(_ context.Context, c string, offset, limit int) ([]domain.Message, int64, error) {
	f.gotCalls++
	f.gotCustomer, f.gotOffset, f.gotLim = c, offset, limit
	return f.messages, 42, f.err
}

func (f *fakeSvc) GetAccount(context.Context, string) (domain.LoyaltyAccount, error) {
	f.gotCalls++
	if f.err != nil {
		return domain.LoyaltyAccount{}, f.err
	}
	return f.accounts[0], nil
}

func (f *fakeSvc) ListAccounts(_ context.Context, c string) ([]domain.LoyaltyAccount, error) {
	f.gotCalls++
	f.gotCustomer = c
	return f.accounts, f.err
}

func (f *fakeSvc) ListTransactions(_ context.Context, c string, offset, limit int) ([]domain.Transaction, int64, error) {
	f.gotCalls++
	f.gotCustomer, f.gotOffset, f.gotLim = c, offset, limit
	return f.txs, 7, f.err
}

func (f *fakeSvc) GetTransaction(context.Context, string) (domain.Transaction, error) {
	f.gotCalls++
	if f.err != nil {
		return domain.Transaction{}, f.err
	}
	return f.txs[0], nil
}

func (f *fakeSvc) Redeem(context.Context, string, int64, string, string, string) (string, error) {
	return "", f.err
}

func (f *fakeSvc) RedemptionLimit(string, string) (domain.RedemptionLimit, error) {
	return domain.RedemptionLimit{}, f.err
}

func (f *fakeSvc) ExpirePoints(context.Context) (int64, error) { return 0, f.err }

var t0 = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

func newSvc() *fakeSvc {
	sent, exp := t0.Add(time.Second), t0.AddDate(1, 0, 0)
	return &fakeSvc{
		messages: []domain.Message{{ID: "m-1", Type: domain.TypeOrderCompleted, ChannelType: "log", State: domain.StateCompleted,
			Subject: "s", Content: "c", CustomerID: "cust-1", OrderID: "o-1", CreatedAt: t0, SendTime: &sent},
			{ID: "m-2", Type: domain.TypeOrderCreated, ChannelType: "log", State: domain.StateInitial, CustomerID: "cust-1", OrderID: "o-1", CreatedAt: t0}},
		txs: []domain.Transaction{
			{ID: "t-2", CustomerID: "cust-1", Type: domain.TxReversal, Points: -99, OrderID: "o-1", CreatedAt: t0.Add(time.Hour)},
			{ID: "t-1", CustomerID: "cust-1", Type: domain.TxAccrual, Points: 99, OrderID: "o-1", ExpiresAt: &exp, CreatedAt: t0},
			{ID: "t-3", CustomerID: "cust-1", Type: domain.TxRedemption, Points: -5, Reference: "r-1", CreatedAt: t0},
		},
		accounts: []domain.LoyaltyAccount{{ID: "a-1", CustomerID: "cust-1", Balance: 99, CreatedAt: t0, UpdatedAt: t0}},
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

// token mints a token of the test issuer.
func token(sub string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: sub, Scopes: scopes})
}

// customerToken is a customer's token: the plain scopes and the customer claim.
func customerToken(customer string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: "auth0|" + customer, Scopes: scopes, Customer: customer})
}

// operatorToken holds every scope the API checks: the token get sends.
func operatorToken() string {
	return token("test-operator", handler.ScopeMessageReadAny, handler.ScopeLoyaltyReadAny)
}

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
func get(h http.Handler, path string) *httptest.ResponseRecorder {
	return getAs(h, operatorToken(), path)
}

// getAs sends GET path with the bearer token tok (none when empty).
func getAs(h http.Handler, tok, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestListMessages_ByReceiver(t *testing.T) {
	svc := newSvc()
	rec := get(serve(svc), handler.MessagePath+"?receiver.id=cust-1&offset=1&limit=5")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "42", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, "cust-1", svc.gotCustomer)
	assert.Equal(t, 1, svc.gotOffset)
	assert.Equal(t, 5, svc.gotLim)
	var out []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Len(t, out, 2)
	assert.Equal(t, "m-1", out[0]["id"])
	assert.Equal(t, handler.MessagePath+"/m-1", out[0]["href"])
	assert.Equal(t, "CommunicationMessage", out[0]["@type"])
	assert.Equal(t, "orderCompleted", out[0]["type"])
	assert.Equal(t, "log", out[0]["messageType"])
	assert.Equal(t, "completed", out[0]["state"])
	assert.Equal(t, "2026-12-25T10:00:01Z", out[0]["sendTime"])
	assert.Equal(t, []any{map[string]any{"id": "cust-1", "role": "customer", "@referredType": "Customer"}}, out[0]["receiver"])
	assert.Equal(t, []any{map[string]any{"name": "orderId", "value": "o-1"}}, out[0]["characteristic"])
	assert.NotContains(t, out[1], "sendTime", "an unsent message has no sendTime")
}

func TestListMessages_DefaultsAndBadInput(t *testing.T) {
	svc := newSvc()
	require.Equal(t, http.StatusOK, get(serve(svc), handler.MessagePath+"?receiver.id=c").Code)
	assert.Equal(t, 0, svc.gotOffset)
	assert.Equal(t, 100, svc.gotLim)

	for _, q := range []string{"offset=-1", "offset=x", "limit=0", "limit=501", "limit=x"} {
		rec := get(serve(svc), handler.MessagePath+"?receiver.id=c&"+q)
		assert.Equal(t, http.StatusBadRequest, rec.Code, q)
	}
}

func TestMissingCustomerIsABadRequest(t *testing.T) {
	svc := newSvc()
	svc.err = domain.ErrInvalidRequest
	for _, path := range []string{handler.MessagePath, handler.AccountPath} {
		rec := get(serve(svc), path)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		var body map[string]string
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal(t, "badRequest", body["code"])
		assert.Equal(t, "400", body["status"])
	}
}

func TestGetMessageAndAccount(t *testing.T) {
	svc := newSvc()
	rec := get(serve(svc), handler.MessagePath+"/m-1")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"id":"m-1"`)

	rec = get(serve(svc), handler.AccountPath+"/a-1")
	require.Equal(t, http.StatusOK, rec.Code)
	var a map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &a))
	assert.Equal(t, "LoyaltyAccount", a["@type"])
	assert.Equal(t, "active", a["status"])
	assert.Equal(t, map[string]any{"amount": float64(99), "unit": "point"}, a["balance"])
	assert.Equal(t, []any{map[string]any{"id": "cust-1", "role": "customer", "@referredType": "Customer"}}, a["relatedParty"])
	assert.Equal(t, handler.AccountPath+"/a-1", a["href"])
}

func TestListAccounts_ByRelatedParty(t *testing.T) {
	svc := newSvc()
	rec := get(serve(svc), handler.AccountPath+"?relatedParty.id=cust-1")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "1", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, "cust-1", svc.gotCustomer)
	assert.Contains(t, rec.Body.String(), `"amount":99`)
}

func TestListTransactions_IsTheCustomersLedger(t *testing.T) {
	svc := newSvc()
	rec := get(serve(svc), handler.TransactionPath+"?relatedParty.id=cust-1&offset=2&limit=3")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "7", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, "cust-1", svc.gotCustomer)
	assert.Equal(t, 2, svc.gotOffset)
	assert.Equal(t, 3, svc.gotLim)
	var out []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Len(t, out, 3)
	assert.Equal(t, "LoyaltyTransaction", out[0]["@type"])
	assert.Equal(t, "reversal", out[0]["transactionType"])
	assert.Equal(t, map[string]any{"amount": float64(-99), "unit": "point"}, out[0]["points"], "points are signed")
	assert.Equal(t, handler.TransactionPath+"/t-2", out[0]["href"])
	assert.Equal(t, []any{map[string]any{"id": "cust-1", "role": "customer", "@referredType": "Customer"}}, out[0]["relatedParty"])
	assert.Equal(t, []any{map[string]any{"name": "orderId", "value": "o-1"}}, out[0]["characteristic"])
	assert.Equal(t, "2026-12-25T11:00:00Z", out[0]["date"])
	assert.NotContains(t, out[0], "expirationDate")
	assert.Equal(t, "2027-12-25T10:00:00Z", out[1]["expirationDate"])
	assert.Equal(t, []any{map[string]any{"name": "reference", "value": "r-1"}}, out[2]["characteristic"])

	svc.txs = nil
	empty := get(serve(svc), handler.TransactionPath+"?relatedParty.id=cust-1")
	assert.JSONEq(t, "[]", empty.Body.String())
	assert.Equal(t, 100, svc.gotLim, "default paging")
}

func TestGetTransaction(t *testing.T) {
	svc := newSvc()
	rec := get(serve(svc), handler.TransactionPath+"/t-2")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"id":"t-2"`)
}

func TestLedgerFailuresAndBadInput(t *testing.T) {
	svc := newSvc()
	for _, q := range []string{"offset=-1", "limit=0", "limit=501", "limit=x"} {
		assert.Equal(t, http.StatusBadRequest, get(serve(svc), handler.TransactionPath+"?relatedParty.id=c&"+q).Code, q)
	}
	svc.err = domain.ErrInvalidRequest
	assert.Equal(t, http.StatusBadRequest, get(serve(svc), handler.TransactionPath).Code, "a customer is required")
	svc.err = domain.ErrNotFound
	assert.Equal(t, http.StatusNotFound, get(serve(svc), handler.TransactionPath+"/x").Code)
	svc.err = errors.New("secret")
	rec := get(serve(svc), handler.TransactionPath+"?relatedParty.id=c")
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.NotContains(t, rec.Body.String(), "secret")
}

func TestFailuresMapToStatuses(t *testing.T) {
	svc := newSvc()
	svc.err = domain.ErrNotFound
	for _, path := range []string{handler.MessagePath + "/x", handler.AccountPath + "/x"} {
		assert.Equal(t, http.StatusNotFound, get(serve(svc), path).Code)
	}

	svc.err = errors.New("secret database detail")
	for _, path := range []string{handler.MessagePath + "/x", handler.AccountPath + "/x", handler.MessagePath + "?receiver.id=c", handler.AccountPath + "?relatedParty.id=c"} {
		rec := get(serve(svc), path)
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.NotContains(t, rec.Body.String(), "secret", "the cause is never sent")
	}
}

func TestUnknownPathIsAJSON404(t *testing.T) {
	rec := get(serve(newSvc()), "/nope")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	assert.Equal(t, http.StatusNotFound, get(serve(newSvc()), handler.AccountPath+"/").Code)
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

	req := httptest.NewRequest(http.MethodGet, handler.AccountPath+"/a-1", nil)
	req.Header.Set("Authorization", "Bearer "+operatorToken())
	serve(newSvc()).ServeHTTP(&brokenWriter{header: http.Header{}}, req)

	assert.Contains(t, buf.String(), "failed to write the response")
}

func TestEvents_DecodeAndRoute(t *testing.T) {
	svc := newSvc()
	ev := handler.NewEvents(svc)
	ctx := context.Background()

	require.NoError(t, ev.HandleOrderCreated(ctx, []byte(`{"sagaId":"s","orderId":"o-1","customerId":"c-1"}`)))
	require.NoError(t, ev.HandleOrderCompleted(ctx, []byte(`{"orderId":"o-2","customerId":"c-2","items":[{"unitAmount":3}]}`)))

	require.Len(t, svc.created, 1)
	assert.Equal(t, domain.OrderEvent{OrderID: "o-1", CustomerID: "c-1"}, svc.created[0])
	require.Len(t, svc.completed, 1)
	assert.Equal(t, "o-2", svc.completed[0].OrderID)
	assert.JSONEq(t, `[{"unitAmount":3}]`, string(svc.completed[0].Items))
}

func TestEvents_HeldCancelledAndReviewedCarryTheirOutcome(t *testing.T) {
	svc := newSvc()
	ev := handler.NewEvents(svc)
	ctx := context.Background()

	require.NoError(t, ev.HandleOrderHeld(ctx, []byte(`{"sagaId":"s","orderId":"o-1","customerId":"c-1","reasons":["x"]}`)))
	require.NoError(t, ev.HandleOrderCancelled(ctx, []byte(`{"sagaId":"s","orderId":"o-2","result":"cancelled"}`)))
	require.NoError(t, ev.HandleOrderReviewed(ctx, []byte(`{"orderId":"o-3","decision":"rejected","result":"applied","reason":"no"}`)))

	assert.Equal(t, []domain.OrderEvent{{OrderID: "o-1", CustomerID: "c-1"}}, svc.held)
	assert.Equal(t, []domain.OrderEvent{{OrderID: "o-2", Result: "cancelled"}}, svc.cancelled)
	assert.Equal(t, []domain.OrderEvent{{OrderID: "o-3", Decision: "rejected", Result: "applied"}}, svc.reviewed)

	for _, h := range []func(context.Context, []byte) error{ev.HandleOrderHeld, ev.HandleOrderCancelled, ev.HandleOrderReviewed} {
		assert.True(t, errors.Is(h(ctx, []byte(`nope`)), rabbitmq.ErrPermanent), "undecodable is dead-lettered")
	}
}

func TestEvents_BillIssuedCarriesTheBillAndFailsAsOrderEventsDo(t *testing.T) {
	svc := newSvc()
	ev := handler.NewEvents(svc)
	ctx := context.Background()
	payload := `{"billId":"b-1","billingAccountId":"c-1","customerId":"c-1","period":"2026-12","currency":"EUR",
		"gross":"12.00","amountDue":"2.95","billDate":"2026-12-25T10:00:00Z","extra":"ignored"}`

	require.NoError(t, ev.HandleBillIssued(ctx, []byte(payload)))

	assert.Equal(t, []domain.BillEvent{{
		BillID: "b-1", CustomerID: "c-1", Period: "2026-12", Currency: "EUR", Gross: "12.00", AmountDue: "2.95",
		BillDate: "2026-12-25T10:00:00Z",
	}}, svc.bills)

	assert.True(t, errors.Is(ev.HandleBillIssued(ctx, []byte(`nope`)), rabbitmq.ErrPermanent), "undecodable is dead-lettered")
	svc.err = fmt.Errorf("%w: billId is not a UUID", domain.ErrInvalidEvent)
	assert.True(t, errors.Is(ev.HandleBillIssued(ctx, []byte(`{}`)), rabbitmq.ErrPermanent), "an invalid event is dead-lettered")
	svc.err = errors.New("database down")
	err := ev.HandleBillIssued(ctx, []byte(`{}`))
	require.Error(t, err)
	assert.False(t, rabbitmq.IsPermanent(err), "a transient failure is retried")
}

// A bill that owes the customer money is published with gross and amountDue clamped to 0.00 and
// the field creditBalance, which the service does not read: the event is accepted.
func TestEvents_BillIssuedWithACreditBalanceIsAccepted(t *testing.T) {
	svc := newSvc()
	payload := `{"billId":"b-2","billingAccountId":"c-1","customerId":"c-1","period":"2026-12","currency":"EUR",
		"gross":"0.00","amountDue":"0.00","creditBalance":"7.74","billDate":"2026-12-25T10:00:00Z"}`

	require.NoError(t, handler.NewEvents(svc).HandleBillIssued(context.Background(), []byte(payload)))

	assert.Equal(t, []domain.BillEvent{{
		BillID: "b-2", CustomerID: "c-1", Period: "2026-12", Currency: "EUR", Gross: "0.00", AmountDue: "0.00",
		BillDate: "2026-12-25T10:00:00Z",
	}}, svc.bills)
}

func TestListMessages_ABillMessageNamesItsBillNotAnOrder(t *testing.T) {
	svc := newSvc()
	svc.messages = []domain.Message{{ID: "m-9", Type: domain.TypeBillIssued, ChannelType: "log", State: domain.StateCompleted,
		CustomerID: "cust-1", BillID: "b-1", CreatedAt: t0}}

	rec := get(serve(svc), handler.MessagePath+"?receiver.id=cust-1")

	require.Equal(t, http.StatusOK, rec.Code)
	var out []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Len(t, out, 1)
	assert.Equal(t, "billIssued", out[0]["type"])
	assert.Equal(t, []any{map[string]any{"name": "billId", "value": "b-1"}}, out[0]["characteristic"])
}

func TestEvents_PermanentVersusTransientFailures(t *testing.T) {
	svc := newSvc()
	ev := handler.NewEvents(svc)
	ctx := context.Background()
	isPermanent := func(err error) bool { return errors.Is(err, rabbitmq.ErrPermanent) }

	assert.True(t, isPermanent(ev.HandleOrderCreated(ctx, []byte(`not json`))), "undecodable")
	assert.True(t, isPermanent(ev.HandleOrderCompleted(ctx, []byte(`[]`))), "a JSON array is not an event")

	svc.err = domain.ErrInvalidEvent
	assert.True(t, isPermanent(ev.HandleOrderCompleted(ctx, []byte(`{}`))), "an invalid event is dead-lettered")

	svc.err = fmt.Errorf("%w: customer c has party type %q", domain.ErrUnclassifiedCustomer, "")
	assert.True(t, isPermanent(ev.HandleOrderCompleted(ctx, []byte(`{}`))), "a customer of unknown type is dead-lettered for an operator")

	svc.err = fmt.Errorf("%w: item i1 has a price but no taxRate", domain.ErrInvalidEvent)
	assert.True(t, isPermanent(ev.HandleOrderCompleted(ctx, []byte(`{}`))), "a B2C item of unknown VAT is dead-lettered, not retried")

	svc.err = errors.New("database down")
	err := ev.HandleOrderCompleted(ctx, []byte(`{}`))
	require.Error(t, err)
	assert.False(t, rabbitmq.IsPermanent(err), "a transient failure is retried")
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

	req := httptest.NewRequest(http.MethodGet, "/x?receiver.id=cust-secret", nil)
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

// resendAs sends POST .../communicationMessage/{id}/resend with the bearer token tok (none when empty).
func resendAs(h http.Handler, tok, id string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, handler.MessagePath+"/"+id+"/resend", nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func resender() string { return token("op-7", handler.ScopeMessageResendAny) }

func TestResend_AnOperatorResendsAMessage(t *testing.T) {
	svc := newSvc()
	svc.resendOut = svc.messages[0]
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)

	rec := resendAs(serve(svc), resender(), "m-2")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "m-2", svc.resent)
	assert.Equal(t, "op-7", svc.resendUser, "the operator is the audit user")
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	assert.Equal(t, "m-1", out["id"])
	assert.Equal(t, domain.StateCompleted, out["state"])
	assert.Contains(t, logs.String(), `"actor":"op-7"`)
}

func TestResend_IsRefusedWithoutTheOperatorScope(t *testing.T) {
	for name, tok := range map[string]string{
		"no scope":        token("op"),
		"read any":        operatorToken(),
		"customer":        customerToken("cust-1", handler.ScopeMessageRead, handler.ScopeLoyaltyRead),
		"customer + any?": customerToken("cust-1", handler.ScopeMessageReadAny),
	} {
		svc := newSvc()
		rec := resendAs(serve(svc), tok, "m-2")
		assert.Equal(t, http.StatusForbidden, rec.Code, name)
		assert.Contains(t, rec.Header().Get("WWW-Authenticate"), handler.ScopeMessageResendAny)
		assert.Zero(t, svc.gotCalls, name+": the use case was never reached")
	}
}

func TestResend_NeedsAValidToken(t *testing.T) {
	good := resender()
	for _, tok := range []string{"", "forged", apiauthtest.Tamper(good)} {
		svc := newSvc()
		rec := resendAs(serve(svc), tok, "m-2")
		assert.Equal(t, http.StatusUnauthorized, rec.Code, tok)
		assert.Zero(t, svc.gotCalls)
	}
}

func TestResend_MapsTheUseCaseOutcomeToAStatus(t *testing.T) {
	for err, want := range map[error]int{
		domain.ErrNotFound:         http.StatusNotFound,
		domain.ErrResendInProgress: http.StatusConflict,
		domain.ErrSendFailed:       http.StatusBadGateway,
		errors.New("boom"):         http.StatusInternalServerError,
	} {
		svc := newSvc()
		svc.err = err
		rec := resendAs(serve(svc), resender(), "m-2")
		assert.Equal(t, want, rec.Code, err.Error())
	}
}

func TestResend_OnlyPostReachesIt(t *testing.T) {
	svc := newSvc()
	rec := getAs(serve(svc), resender(), handler.MessagePath+"/m-2/resend")
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	assert.Equal(t, "POST", rec.Header().Get("Allow"))
	assert.Zero(t, svc.gotCalls)
}

func replayer() string { return token("op-9", handler.ScopeLoyaltyReplayAny) }

func replayAs(h http.Handler, tok, id string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, handler.DeadLetterPath+"/"+id+"/replay", nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func aDeadLetter() domain.DeadLetter {
	at := t0.Add(time.Hour)
	return domain.DeadLetter{
		OrderID: "o-1", CustomerID: "cust-1", Items: json.RawMessage(`[{"unitAmount":1}]`), Reason: domain.ReasonUnknownVAT,
		Detail: "d", State: domain.DeadLetterOpen, DeadLetteredAt: t0, Replays: 1, ReplayedAt: &at,
	}
}

func TestDeadLetters_AnOperatorListsThemWithTheirReasons(t *testing.T) {
	svc := newSvc()
	open := aDeadLetter()
	fresh := aDeadLetter()
	fresh.OrderID, fresh.ReplayedAt, fresh.Replays, fresh.Reason = "o-2", nil, 0, domain.ReasonUnclassifiedCustomer
	svc.deadLetters = []domain.DeadLetter{open, fresh}

	rec := getAs(serve(svc), replayer(), handler.DeadLetterPath+"?state=dead_lettered&reason=unknown_vat&offset=5&limit=7")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, [2]string{"dead_lettered", "unknown_vat"}, svc.listFilter)
	assert.Equal(t, 5, svc.gotOffset)
	assert.Equal(t, 7, svc.gotLim)
	assert.Equal(t, "2", rec.Header().Get("X-Total-Count"))
	var out []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Len(t, out, 2)
	assert.Equal(t, "o-1", out[0]["orderId"])
	assert.Equal(t, "unknown_vat", out[0]["reason"])
	assert.Equal(t, "cust-1", out[0]["customerId"])
	assert.Equal(t, "2026-12-25T11:00:00Z", out[0]["replayedAt"])
	assert.NotContains(t, out[1], "replayedAt")
	assert.NotContains(t, out[0], "items", "order data is not shown")
}

func TestDeadLetters_ListFailuresAndBadInput(t *testing.T) {
	svc := newSvc()
	rec := getAs(serve(svc), replayer(), handler.DeadLetterPath+"?limit=0")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	svc.err = domain.ErrInvalidRequest
	rec = getAs(serve(svc), replayer(), handler.DeadLetterPath+"?state=bogus")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	svc.err = errors.New("boom")
	rec = getAs(serve(svc), replayer(), handler.DeadLetterPath)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestDeadLetters_NeedTheOperatorScopeAndAToken(t *testing.T) {
	for name, tok := range map[string]string{
		"no scope":   token("op"),
		"read any":   operatorToken(),
		"resend":     resender(),
		"a customer": customerToken("cust-1", handler.ScopeMessageRead, handler.ScopeLoyaltyRead),
	} {
		svc := newSvc()
		assert.Equal(t, http.StatusForbidden, getAs(serve(svc), tok, handler.DeadLetterPath).Code, name)
		rec := replayAs(serve(svc), tok, "o-1")
		assert.Equal(t, http.StatusForbidden, rec.Code, name)
		assert.Contains(t, rec.Header().Get("WWW-Authenticate"), handler.ScopeLoyaltyReplayAny)
		assert.Zero(t, svc.gotCalls, name+": the use case was never reached")
	}
	good := replayer()
	for _, tok := range []string{"", "forged", apiauthtest.Tamper(good)} {
		svc := newSvc()
		assert.Equal(t, http.StatusUnauthorized, replayAs(serve(svc), tok, "o-1").Code, tok)
		assert.Equal(t, http.StatusUnauthorized, getAs(serve(svc), tok, handler.DeadLetterPath).Code, tok)
		assert.Zero(t, svc.gotCalls)
	}
}

func TestReplay_AnOperatorReplaysAnOrder(t *testing.T) {
	svc := newSvc()
	d := aDeadLetter()
	d.State = domain.DeadLetterAccrued
	svc.replayOut = domain.Replay{DeadLetter: d, Credited: true, Points: 120}
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)

	rec := replayAs(serve(svc), replayer(), "o-1")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "o-1", svc.replayed)
	assert.Equal(t, "op-9", svc.replayUser, "the operator is the audit user")
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	assert.Equal(t, "accrued", out["state"])
	assert.Equal(t, true, out["credited"])
	assert.EqualValues(t, 120, out["points"])
	assert.Contains(t, logs.String(), `"actor":"op-9"`)
}

func TestReplay_ANoOpIsA200WithCreditedFalse(t *testing.T) {
	svc := newSvc()
	svc.replayOut = domain.Replay{DeadLetter: aDeadLetter()}
	rec := replayAs(serve(svc), replayer(), "o-1")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"credited":false`)
}

func TestReplay_MapsTheOutcomeToAStatusAndTheReason(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
		reason string
	}{
		"no dead letter": {domain.ErrNotFound, http.StatusNotFound, ""},
		"held":           {domain.ErrReplayInProgress, http.StatusConflict, ""},
		"boom":           {errors.New("boom"), http.StatusInternalServerError, ""},
		"unclassified":   {&domain.ReplayRefused{Reason: domain.ReasonUnclassifiedCustomer, Err: errors.New("x")}, http.StatusUnprocessableEntity, "unclassified_customer"},
		"unknown vat":    {fmt.Errorf("wrapped: %w", &domain.ReplayRefused{Reason: domain.ReasonUnknownVAT, Err: errors.New("x")}), http.StatusUnprocessableEntity, "unknown_vat"},
		"lookup failed":  {&domain.ReplayRefused{Reason: domain.ReasonCustomerLookupFailed, Err: errors.New("x")}, http.StatusBadGateway, "customer_lookup_failed"},
	} {
		svc := newSvc()
		svc.err = tc.err
		rec := replayAs(serve(svc), replayer(), "o-1")
		assert.Equal(t, tc.status, rec.Code, name)
		if tc.reason != "" {
			var out map[string]string
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), name)
			assert.Equal(t, tc.reason, out["reason"], name)
			assert.Contains(t, out["message"], tc.reason, name)
			assert.NotEmpty(t, out["code"], name)
		}
	}
}

func TestReplay_OnlyPostReachesIt(t *testing.T) {
	svc := newSvc()
	rec := getAs(serve(svc), replayer(), handler.DeadLetterPath+"/o-1/replay")
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	assert.Equal(t, "POST", rec.Header().Get("Allow"))
	assert.Zero(t, svc.gotCalls)
}

func TestHandleDeadLetter_KeepsOnlyCompletedEvents(t *testing.T) {
	ctx := context.Background()
	cause := errors.New("no answer")
	payload := []byte(`{"orderId":"` + "o-1" + `","customerId":"cust-1","items":[{"unitAmount":1}]}`)

	svc := newSvc()
	handler.NewEvents(svc).HandleDeadLetter(ctx, rabbitmq.EvtOrderManagementCompleted, payload, cause)
	assert.Equal(t, "o-1", svc.dlEvent.OrderID)
	assert.Equal(t, "cust-1", svc.dlEvent.CustomerID)
	assert.JSONEq(t, `[{"unitAmount":1}]`, string(svc.dlEvent.Items))
	assert.Equal(t, cause, svc.dlCause)

	other := newSvc()
	handler.NewEvents(other).HandleDeadLetter(ctx, rabbitmq.EvtOrderManagementCreated, payload, cause)
	handler.NewEvents(other).HandleDeadLetter(ctx, rabbitmq.EvtOrderManagementCompleted, []byte(`not json`), cause)
	assert.Zero(t, other.dlCalls, "other events, and a payload that is no event, are left to the DLQ")
}

func TestHandleDeadLetter_AFailureToKeepIsLoggedWithTheIds(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(old)
	svc := newSvc()
	svc.dlErr = errors.New("db down")
	handler.NewEvents(svc).HandleDeadLetter(context.Background(), rabbitmq.EvtOrderManagementCompleted,
		[]byte(`{"orderId":"o-1","customerId":"cust-1"}`), fmt.Errorf("%w: x", domain.ErrUnclassifiedCustomer))
	assert.Contains(t, logs.String(), `"orderId":"o-1"`)
	assert.Contains(t, logs.String(), `"reason":"unclassified_customer"`)
	assert.Contains(t, logs.String(), "q.customer.engagement.dlq")
}

// An event refused because another transaction holds its message is transient: the consumer
// retries it (not dead-lettered), and by then the holder has settled the message.
func TestEvents_AHeldMessageIsRetriedNotDeadLettered(t *testing.T) {
	svc := newSvc()
	ev := handler.NewEvents(svc)
	ctx := context.Background()
	svc.err = domain.ErrResendInProgress

	orderErr := ev.HandleOrderCreated(ctx, []byte(`{"orderId":"o-1","customerId":"c-1"}`))
	require.ErrorIs(t, orderErr, domain.ErrResendInProgress)
	assert.False(t, rabbitmq.IsPermanent(orderErr))

	billErr := ev.HandleBillIssued(ctx, []byte(`{"billId":"b-1","customerId":"c-1"}`))
	require.ErrorIs(t, billErr, domain.ErrResendInProgress)
	assert.False(t, rabbitmq.IsPermanent(billErr))
}

func TestEvents_AppointmentBookedCarriesTheAppointmentAndFailsAsOrderEventsDo(t *testing.T) {
	svc := newSvc()
	ev := handler.NewEvents(svc)
	ctx := context.Background()
	payload := `{"appointment":{"id":"a-1","status":"confirmed","technicianId":"t-1","startDateTime":"2027-01-05T09:00:00Z",
		"endDateTime":"2027-01-05T11:00:00Z","customerId":"c-1","productOrderId":"o-1","placeId":"p-1","workOrderId":"w-1"}}`

	require.NoError(t, ev.HandleAppointmentBooked(ctx, []byte(payload)))

	assert.Equal(t, []domain.AppointmentEvent{{
		AppointmentID: "a-1", CustomerID: "c-1", OrderID: "o-1",
		Start: time.Date(2027, 1, 5, 9, 0, 0, 0, time.UTC), End: time.Date(2027, 1, 5, 11, 0, 0, 0, time.UTC),
	}}, svc.booked)

	assert.True(t, errors.Is(ev.HandleAppointmentBooked(ctx, []byte(`nope`)), rabbitmq.ErrPermanent), "undecodable is dead-lettered")
	svc.err = fmt.Errorf("%w: appointment id is not a UUID", domain.ErrInvalidEvent)
	assert.True(t, errors.Is(ev.HandleAppointmentBooked(ctx, []byte(`{}`)), rabbitmq.ErrPermanent), "an invalid event is dead-lettered")
	svc.err = errors.New("database down")
	err := ev.HandleAppointmentBooked(ctx, []byte(`{}`))
	require.Error(t, err)
	assert.False(t, rabbitmq.IsPermanent(err), "a transient failure is retried")
}

func TestEvents_WorkOrderCompletedCarriesTheAppointmentAndNoCustomer(t *testing.T) {
	svc := newSvc()
	ev := handler.NewEvents(svc)
	ctx := context.Background()
	payload := `{"workOrder":{"id":"w-1","state":"completed","type":"installation","appointmentId":"a-1","productOrderId":"o-1",
		"completionDate":"2027-01-05T10:30:00Z"}}`

	require.NoError(t, ev.HandleWorkOrderCompleted(ctx, []byte(payload)))

	assert.Equal(t, []domain.AppointmentEvent{{AppointmentID: "a-1", OrderID: "o-1"}}, svc.visited)

	assert.True(t, errors.Is(ev.HandleWorkOrderCompleted(ctx, []byte(`nope`)), rabbitmq.ErrPermanent), "undecodable is dead-lettered")
	assert.True(t, errors.Is(ev.HandleWorkOrderCompleted(ctx, []byte(`{"workOrder":{"state":"inProgress","appointmentId":"a-1"}}`)), rabbitmq.ErrPermanent),
		"a work order that is not completed is dead-lettered")
	assert.Len(t, svc.visited, 1, "the refused event reached no use case")
	svc.err = fmt.Errorf("%w: appointment id is not a UUID", domain.ErrInvalidEvent)
	assert.True(t, errors.Is(ev.HandleWorkOrderCompleted(ctx, []byte(`{"workOrder":{"state":"completed"}}`)), rabbitmq.ErrPermanent))
	svc.err = errors.New("database down")
	err := ev.HandleWorkOrderCompleted(ctx, []byte(`{"workOrder":{"state":"completed"}}`))
	require.Error(t, err)
	assert.False(t, rabbitmq.IsPermanent(err), "a transient failure is retried")
}

func TestListMessages_AnAppointmentMessageNamesItsAppointmentNotAnOrder(t *testing.T) {
	svc := newSvc()
	svc.messages = []domain.Message{{ID: "m-10", Type: domain.TypeAppointmentBooked, ChannelType: "log", State: domain.StateCompleted,
		CustomerID: "cust-1", AppointmentID: "a-1", CreatedAt: t0}}

	rec := get(serve(svc), handler.MessagePath+"?receiver.id=cust-1")

	require.Equal(t, http.StatusOK, rec.Code)
	var out []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Len(t, out, 1)
	assert.Equal(t, "appointmentBooked", out[0]["type"])
	assert.Equal(t, []any{map[string]any{"name": "appointmentId", "value": "a-1"}}, out[0]["characteristic"])
}
