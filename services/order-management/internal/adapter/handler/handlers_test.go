package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth"
	"tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/adapter/handler"
	"tmf/services/order-management/internal/core/domain"
	"tmf/services/order-management/internal/core/ports"
)

type fakeUC struct {
	cmds      []domain.CreateCommand
	err       error
	order     domain.ProductOrder
	orders    []domain.ProductOrder
	offset    int
	limit     int
	listErr   error
	filter    domain.OrderFilter
	cancels   []domain.CancelCommand
	completes []domain.CompleteCommand
	holds     []domain.HoldCommand
	reviews   []domain.ReviewCommand
	reviewCtx []context.Context
	fulfils   []domain.FulfilmentCommand
	installs  []domain.InstallationCommand
	requests  []domain.CancelRequest
	requested []context.Context
	terminate []domain.TerminationRequest
	created   domain.ProductOrder
}

func (f *fakeUC) TerminateProducts(_ context.Context, r domain.TerminationRequest) (domain.ProductOrder, error) {
	f.terminate = append(f.terminate, r)
	return f.created, f.err
}

func (f *fakeUC) RequestCancel(ctx context.Context, r domain.CancelRequest) (string, error) {
	f.requests = append(f.requests, r)
	f.requested = append(f.requested, ctx)
	return domain.CancelResultCancelled, f.err
}

func (f *fakeUC) RecordInstallation(_ context.Context, c domain.InstallationCommand) error {
	f.installs = append(f.installs, c)
	return f.err
}

func (f *fakeUC) RecordFulfilment(_ context.Context, c domain.FulfilmentCommand) error {
	f.fulfils = append(f.fulfils, c)
	return f.err
}

func (f *fakeUC) HoldOrder(_ context.Context, c domain.HoldCommand) error {
	f.holds = append(f.holds, c)
	return f.err
}

func (f *fakeUC) ReviewOrder(ctx context.Context, c domain.ReviewCommand) error {
	f.reviews = append(f.reviews, c)
	f.reviewCtx = append(f.reviewCtx, ctx)
	return f.err
}

func (f *fakeUC) CompleteOrder(_ context.Context, c domain.CompleteCommand) error {
	f.completes = append(f.completes, c)
	return f.err
}

func (f *fakeUC) CancelOrder(_ context.Context, c domain.CancelCommand) error {
	f.cancels = append(f.cancels, c)
	return f.err
}

func (f *fakeUC) CreateOrder(_ context.Context, c domain.CreateCommand) error {
	f.cmds = append(f.cmds, c)
	return f.err
}

func (f *fakeUC) GetOrder(context.Context, string) (domain.ProductOrder, error) {
	return f.order, f.err
}

func (f *fakeUC) ListOrders(_ context.Context, filter domain.OrderFilter, offset, limit int) ([]domain.ProductOrder, error) {
	f.filter = filter
	f.offset, f.limit = offset, limit
	return f.orders, f.listErr
}

func TestHandleCreate_PassesTheCartPayloadToTheUseCase(t *testing.T) {
	uc := &fakeUC{}
	payload := []byte(`{"sagaId":"s1","cartId":"c1","customerId":"u1","items":[{"offeringId":"o"}]}`)

	require.NoError(t, handler.NewOrderHandler(uc).HandleCreate(context.Background(), payload))

	require.Len(t, uc.cmds, 1)
	assert.Equal(t, domain.CreateCommand{SagaID: "s1", CartID: "c1", CustomerID: "u1", Cart: payload}, uc.cmds[0])
}

func TestHandleCreate_TheCartsOwnIdIsTheCartIdWhenNoCartIdIsSent(t *testing.T) {
	uc := &fakeUC{}

	require.NoError(t, handler.NewOrderHandler(uc).HandleCreate(context.Background(), []byte(`{"sagaId":"s1","id":"cart-9","customerId":"u1"}`)))

	assert.Equal(t, "cart-9", uc.cmds[0].CartID)
}

func TestHandleCreate_ErrorClassification(t *testing.T) {
	boom := errors.New("db down")
	cases := []struct {
		name      string
		payload   string
		err       error
		permanent bool
	}{
		{"not JSON", "{", nil, true},
		{"invalid command", `{"sagaId":"x"}`, domain.ErrInvalidCommand, true},
		{"transient failure", `{"sagaId":"x"}`, boom, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := handler.NewOrderHandler(&fakeUC{err: tc.err}).HandleCreate(context.Background(), []byte(tc.payload))

			require.Error(t, err)
			assert.Equal(t, tc.permanent, errors.Is(err, rabbitmq.ErrPermanent), "permanent: %v", err)
		})
	}
}

func TestHandleCancel_PassesTheCommandToTheUseCase(t *testing.T) {
	uc := &fakeUC{}

	require.NoError(t, handler.NewOrderHandler(uc).HandleCancel(context.Background(),
		[]byte(`{"sagaId":"s1","orderId":"o1","reason":"SagaTimedOut"}`)))

	assert.Equal(t, []domain.CancelCommand{{SagaID: "s1", OrderID: "o1", Reason: "SagaTimedOut"}}, uc.cancels)
}

func TestHandleCancel_ErrorClassification(t *testing.T) {
	boom := errors.New("db down")
	cases := []struct {
		name      string
		payload   string
		err       error
		permanent bool
	}{
		{"not JSON", "{", nil, true},
		{"invalid command", `{"sagaId":"x"}`, domain.ErrInvalidCommand, true},
		{"transient failure", `{"sagaId":"x"}`, boom, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := handler.NewOrderHandler(&fakeUC{err: tc.err}).HandleCancel(context.Background(), []byte(tc.payload))

			require.Error(t, err)
			assert.Equal(t, tc.permanent, errors.Is(err, rabbitmq.ErrPermanent), "permanent: %v", err)
		})
	}
}

func TestHandleSagaStatusChanged_OnlyCompletedCompletesTheOrder(t *testing.T) {
	uc := &fakeUC{}
	h := handler.NewOrderHandler(uc)

	for _, status := range []string{"PENDING", "IN_PROGRESS", "COMPENSATING", "FAILED", "TIMED_OUT"} {
		require.NoError(t, h.HandleSagaStatusChanged(context.Background(), []byte(`{"status":"`+status+`","orderId":"o1"}`)))
	}
	assert.Empty(t, uc.completes)

	require.NoError(t, h.HandleSagaStatusChanged(context.Background(), []byte(`{"sagaId":"s1","status":"COMPLETED","orderId":"o1"}`)))
	assert.Equal(t, []domain.CompleteCommand{{OrderID: "o1"}}, uc.completes)
}

func TestHandleSagaStatusChanged_ErrorClassification(t *testing.T) {
	boom := errors.New("db down")
	cases := []struct {
		name      string
		payload   string
		err       error
		permanent bool
	}{
		{"not JSON", "{", nil, true},
		{"invalid orderId", `{"status":"COMPLETED"}`, domain.ErrInvalidCommand, true},
		{"unknown order", `{"status":"COMPLETED","orderId":"o"}`, domain.ErrNotFound, true},
		{"transient failure", `{"status":"COMPLETED","orderId":"o"}`, boom, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := handler.NewOrderHandler(&fakeUC{err: tc.err}).HandleSagaStatusChanged(context.Background(), []byte(tc.payload))

			require.Error(t, err)
			assert.Equal(t, tc.permanent, errors.Is(err, rabbitmq.ErrPermanent), "permanent: %v", err)
		})
	}
}

// The tokens the REST tests present, and who they identify: an operator, and two customers with
// the customer scopes. fakeAuth stands in for the JWT validation (pkg/apiauth, tested there and
// end to end in cmd/server) so these tests are about what each scope allows.
const (
	tokOperator = "operator"
	tokCustomer = "customer-1"
	tokOther    = "customer-2"
)

type fakeAuth map[string]apiauth.Principal

func (f fakeAuth) Authenticate(_ context.Context, token string) (apiauth.Principal, error) {
	if p, ok := f[token]; ok {
		return p, nil
	}
	return apiauth.Principal{}, errors.New("unknown token")
}

var testAuth = fakeAuth{
	tokOperator: {Subject: "op-1", Scopes: []string{handler.ScopeReadAny, handler.ScopeCancelAny, handler.ScopeCreateAny}},
	tokCustomer: {Subject: "auth0|u1", CustomerID: "cust-1", Scopes: []string{handler.ScopeRead, handler.ScopeCancel, handler.ScopeCreate}},
	tokOther:    {Subject: "auth0|u2", CustomerID: "cust-2", Scopes: []string{handler.ScopeRead, handler.ScopeCancel, handler.ScopeCreate}},
}

func rest(uc ports.OrderUseCase) http.Handler { return handler.NewRestHandler(uc, testAuth).Handler() }

func bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

// get reads path as the operator.
func get(t *testing.T, h http.Handler, path string) (*http.Response, string) {
	t.Helper()
	return getAs(t, h, path, tokOperator)
}

// getAs reads path with token ("" sends no Authorization header).
func getAs(t *testing.T, h http.Handler, path, token string) (*http.Response, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body, err := io.ReadAll(rec.Result().Body)
	require.NoError(t, err)
	return rec.Result(), string(body)
}

func TestRest_GetOrderIsTMF622(t *testing.T) {
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	uc := &fakeUC{order: domain.ProductOrder{
		ID: "o1", SagaID: "s1", CartID: "c1", CustomerID: "u1", State: domain.StateAcknowledged, CreatedAt: created,
		Cart: []byte(`{"items":[{"offeringId":"x","quantity":2}]}`),
	}}

	resp, body := get(t, rest(uc), handler.BasePath+"/o1")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	assert.JSONEq(t, `{"id":"o1","href":"`+handler.BasePath+`/o1","externalId":"s1","state":"acknowledged",
		"orderDate":"2026-12-01T10:00:00Z","cartId":"c1","relatedParty":[{"id":"u1","role":"customer"}],
		"productOrderItem":[{"offeringId":"x","quantity":2}],"@type":"ProductOrder"}`, body)
}

func TestRest_GetOrderWithoutCustomerOrItems(t *testing.T) {
	uc := &fakeUC{order: domain.ProductOrder{ID: "o1", SagaID: "s1", State: "acknowledged", Cart: []byte(`{}`)}}

	_, body := get(t, rest(uc), handler.BasePath+"/o1")

	assert.NotContains(t, body, "relatedParty")
	assert.NotContains(t, body, "productOrderItem")
}

func TestRest_GetOrderFailures(t *testing.T) {
	h := func(err error) http.Handler { return rest(&fakeUC{err: err}) }

	resp, body := get(t, h(domain.ErrNotFound), handler.BasePath+"/o1")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.JSONEq(t, `{"code":"notFound","reason":"order not found"}`, body)

	resp, body = get(t, h(errors.New("db password leaked")), handler.BasePath+"/o1")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.NotContains(t, body, "leaked")
}

func TestRest_ListOrdersPagesAndCounts(t *testing.T) {
	uc := &fakeUC{orders: []domain.ProductOrder{{ID: "a", Cart: []byte(`{}`)}, {ID: "b", Cart: []byte(`{}`)}}}
	h := rest(uc)

	resp, body := get(t, h, handler.BasePath)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "2", resp.Header.Get("X-Result-Count"))
	assert.Contains(t, body, `"id":"a"`)
	assert.Equal(t, 0, uc.offset)
	assert.Equal(t, 100, uc.limit)

	_, _ = get(t, h, handler.BasePath+"?offset=5&limit=7")
	assert.Equal(t, 5, uc.offset)
	assert.Equal(t, 7, uc.limit)
}

func TestRest_ListOrdersPassesTheFilter(t *testing.T) {
	uc := &fakeUC{}
	resp, _ := get(t, rest(uc), handler.BasePath+"?kind=termination&fulfilmentState=open&createdBefore=2026-12-01T10:00:00Z")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, domain.OrderFilter{Kind: "termination", Fulfilment: "open", Before: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)}, uc.filter)
}

// createdBefore carries a time zone: Z, an encoded offset (%2B) and, leniently, a "+" the client left
// unencoded (it arrives as a space) all name the same instant; a date without a zone is a 400.
func TestRest_ListOrdersCreatedBeforeTimeZones(t *testing.T) {
	want := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for _, v := range []string{"2026-12-01T09:00:00Z", "2026-12-01T10:00:00%2B01:00", "2026-12-01T10:00:00+01:00", "2026-12-01T04:00:00-05:00"} {
		uc := &fakeUC{}
		resp, _ := get(t, rest(uc), handler.BasePath+"?createdBefore="+v)
		assert.Equal(t, http.StatusOK, resp.StatusCode, v)
		assert.True(t, want.Equal(uc.filter.Before), v)
	}
	for _, v := range []string{"2026-12-01", "2026-12-01T09:00:00"} {
		resp, body := get(t, rest(&fakeUC{}), handler.BasePath+"?createdBefore="+v)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, v)
		assert.Contains(t, body, "time zone")
	}
}

func TestRest_ListOrdersRejectsABadFilter(t *testing.T) {
	resp, body := get(t, rest(&fakeUC{}), handler.BasePath+"?createdBefore=yesterday")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, body, "createdBefore")

	resp, _ = get(t, rest(&fakeUC{err: nil, listErr: domain.ErrInvalidRequest}), handler.BasePath+"?kind=x")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestRest_ATerminationWhoseServiceOrderFailedSaysSo(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	uc := &fakeUC{order: domain.ProductOrder{ID: "t", Kind: domain.KindTermination, Cart: []byte(`{}`),
		Fulfilment: &domain.Fulfilment{ServiceOrderID: "s", State: domain.FulfilmentFailed, Reason: "service deactivation failed: refused", At: at}}}
	_, body := get(t, rest(uc), handler.BasePath+"/t")
	assert.Contains(t, body, `"fallout":true`)
	assert.Contains(t, body, "Termination failed")
	assert.Contains(t, body, "operator must finish the take-down (service deactivation failed: refused)")
	assert.NotContains(t, body, "Fulfilment failed (fallout)")

	uc.order.Fulfilment.Reason = ""
	_, body = get(t, rest(uc), handler.BasePath+"/t")
	assert.Contains(t, body, "take-down")
	assert.NotContains(t, body, "(service")
}

func TestRest_ListOrdersRejectsBadPaging(t *testing.T) {
	h := rest(&fakeUC{})
	for _, q := range []string{"offset=-1", "offset=x", "limit=0", "limit=501", "limit=x"} {
		resp, _ := get(t, h, handler.BasePath+"?"+q)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, q)
	}
}

func TestRest_ListOrdersFailure(t *testing.T) {
	resp, _ := get(t, rest(&fakeUC{listErr: errors.New("x")}), handler.BasePath)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

func TestRest_UnknownPathIsAJSON404(t *testing.T) {
	resp, body := get(t, rest(&fakeUC{}), "/nope")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.JSONEq(t, `{"code":"notFound","reason":"no such resource"}`, body)
}

type failingWriter struct{ header http.Header }

func (w *failingWriter) Header() http.Header       { return w.header }
func (w *failingWriter) WriteHeader(int)           {}
func (w *failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestRest_ABrokenConnectionIsLoggedNotFatal(t *testing.T) {
	h := rest(&fakeUC{orders: nil})
	assert.NotPanics(t, func() {
		req := httptest.NewRequest(http.MethodGet, handler.BasePath, nil)
		req.Header.Set("Authorization", "Bearer "+tokOperator)
		h.ServeHTTP(&failingWriter{header: http.Header{}}, req)
	})
}

func TestHandleHold_PassesTheCartPayloadAndTheReferralReasonsToTheUseCase(t *testing.T) {
	uc := &fakeUC{}
	payload := []byte(`{"sagaId":"s1","id":"cart-9","customerId":"u1","items":[],"creditReferral":{"reasons":["ARREARS","PRIOR_DEFAULTS"]}}`)

	require.NoError(t, handler.NewOrderHandler(uc).HandleHold(context.Background(), payload))

	assert.Equal(t, []domain.HoldCommand{{
		CreateCommand: domain.CreateCommand{SagaID: "s1", CartID: "cart-9", CustomerID: "u1", Cart: payload},
		Reasons:       []string{"ARREARS", "PRIOR_DEFAULTS"},
	}}, uc.holds)
}

func TestHandleHold_ACartIdWinsOverTheCartsOwnId(t *testing.T) {
	uc := &fakeUC{}
	require.NoError(t, handler.NewOrderHandler(uc).HandleHold(context.Background(), []byte(`{"sagaId":"s1","cartId":"c1","id":"cart-9"}`)))
	assert.Equal(t, "c1", uc.holds[0].CartID)
	assert.Empty(t, uc.holds[0].Reasons)
}

func TestHandleHold_ErrorClassification(t *testing.T) {
	boom := errors.New("db down")
	for _, tc := range []struct {
		name      string
		payload   string
		err       error
		permanent bool
	}{
		{"not JSON", "{", nil, true},
		{"invalid command", `{"sagaId":"x"}`, domain.ErrInvalidCommand, true},
		{"transient failure", `{"sagaId":"x"}`, boom, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := handler.NewOrderHandler(&fakeUC{err: tc.err}).HandleHold(context.Background(), []byte(tc.payload))
			require.Error(t, err)
			assert.Equal(t, tc.permanent, errors.Is(err, rabbitmq.ErrPermanent), "permanent: %v", err)
		})
	}
}

func TestHandleReview_PassesTheDecisionToTheUseCase(t *testing.T) {
	uc := &fakeUC{}
	require.NoError(t, handler.NewOrderHandler(uc).HandleReview(context.Background(),
		[]byte(`{"orderId":"o1","decision":"approved","reason":"verified by phone"}`)))
	assert.Equal(t, []domain.ReviewCommand{{OrderID: "o1", Decision: "approved", Reason: "verified by phone"}}, uc.reviews)
}

func TestHandleReview_ErrorClassification(t *testing.T) {
	boom := errors.New("db down")
	for _, tc := range []struct {
		name      string
		payload   string
		err       error
		permanent bool
	}{
		{"not JSON", "{", nil, true},
		{"invalid command", `{"orderId":"x"}`, domain.ErrInvalidCommand, true},
		{"unknown order", `{"orderId":"o","decision":"approved"}`, domain.ErrNotFound, true},
		{"transient failure", `{"orderId":"o","decision":"approved"}`, boom, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := handler.NewOrderHandler(&fakeUC{err: tc.err}).HandleReview(context.Background(), []byte(tc.payload))
			require.Error(t, err)
			assert.Equal(t, tc.permanent, errors.Is(err, rabbitmq.ErrPermanent), "permanent: %v", err)
		})
	}
}

func TestRest_AHeldOrderCarriesTheReferralReasonsAsATMF622Note(t *testing.T) {
	uc := &fakeUC{order: domain.ProductOrder{
		ID: "o1", SagaID: "s1", State: domain.StateHeld,
		Cart: []byte(`{"creditReferral":{"reasons":["ARREARS","PRIOR_DEFAULTS"]}}`),
	}}
	_, body := get(t, rest(uc), handler.BasePath+"/o1")
	assert.Contains(t, body, `"state":"held"`)
	assert.Contains(t, body, `"note":[{"author":"credit-check","text":"Held for credit review: ARREARS, PRIOR_DEFAULTS"}]`)
}

func TestRest_AHeldOrderWithoutReasonsStillSaysWhyItIsHeld(t *testing.T) {
	uc := &fakeUC{order: domain.ProductOrder{ID: "o1", State: domain.StateHeld, Cart: []byte(`{}`)}}
	_, body := get(t, rest(uc), handler.BasePath+"/o1")
	assert.Contains(t, body, `"text":"Held for credit review"`)
}

func TestRest_OnlyAHeldOrderHasANote(t *testing.T) {
	uc := &fakeUC{order: domain.ProductOrder{ID: "o1", State: domain.StateInProgress, Cart: []byte(`{"creditReferral":{"reasons":["ARREARS"]}}`)}}
	_, body := get(t, rest(uc), handler.BasePath+"/o1")
	assert.NotContains(t, body, "note")
}

// feeCart is a cart as the shopping cart serialises it with an install fee (docs/interfaces/shopping-cart.json):
// the flat fields and the first cartTotalPrice entry are the recurring price, the oneTime entry is the fee.
const feeCart = `{"items":[{"offeringId":"x","quantity":2,"unitAmount":50,"price":{"amount":50,"currency":"EUR"},
	"itemPrice":[{"priceType":"recurring","unitPrice":50,"currency":"EUR"},
	{"priceType":"oneTime","unitPrice":99,"currency":"EUR","taxRate":0.2,"netAmount":198,"taxAmount":39.6}]}],
	"cartTotalPrice":[{"priceType":"recurring","amount":120,"netAmount":100,"taxAmount":20,"taxRate":0.2,"currency":"EUR"},
	{"priceType":"oneTime","amount":237.6,"netAmount":198,"taxAmount":39.6,"taxRate":0.2,"currency":"EUR"}]}`

func TestRest_AnOrderWithAFeeCarriesTheOneTimePriceNextToTheRecurringOne(t *testing.T) {
	uc := &fakeUC{order: domain.ProductOrder{ID: "o1", SagaID: "s1", State: domain.StateAcknowledged, Cart: []byte(feeCart)}}

	_, body := get(t, rest(uc), handler.BasePath+"/o1")

	var got struct {
		Total []map[string]any `json:"orderTotalPrice"`
		Items []struct {
			ItemPrice []map[string]any `json:"itemPrice"`
		} `json:"productOrderItem"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	require.Len(t, got.Total, 2)
	assert.Equal(t, "recurring", got.Total[0]["priceType"])
	assert.InDelta(t, 120, got.Total[0]["amount"], 0.001)
	assert.Equal(t, "oneTime", got.Total[1]["priceType"])
	assert.InDelta(t, 237.6, got.Total[1]["amount"], 0.001)
	assert.InDelta(t, 198, got.Total[1]["netAmount"], 0.001)
	assert.InDelta(t, 39.6, got.Total[1]["taxAmount"], 0.001)
	require.Len(t, got.Items, 1)
	require.Len(t, got.Items[0].ItemPrice, 2)
	assert.Equal(t, "recurring", got.Items[0].ItemPrice[0]["priceType"])
	assert.Equal(t, "oneTime", got.Items[0].ItemPrice[1]["priceType"])
}

func TestRest_AnOrderWithoutAFeeCarriesTheRecurringOrderTotalPrice(t *testing.T) {
	cart := `{"items":[{"offeringId":"x","quantity":1,"itemPrice":[{"priceType":"recurring","unitPrice":120,"currency":"EUR"}]}],
		"cartTotalPrice":[{"priceType":"recurring","amount":120,"currency":"EUR"}]}`
	uc := &fakeUC{order: domain.ProductOrder{ID: "o1", State: domain.StateAcknowledged, Cart: []byte(cart)}}

	_, body := get(t, rest(uc), handler.BasePath+"/o1")

	var got struct {
		Total []map[string]any `json:"orderTotalPrice"`
		Items []struct {
			ItemPrice []map[string]any `json:"itemPrice"`
		} `json:"productOrderItem"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	require.Len(t, got.Items, 1)
	require.Len(t, got.Items[0].ItemPrice, 1, "every item has itemPrice: the recurring entry alone without a fee")
	assert.Equal(t, "recurring", got.Items[0].ItemPrice[0]["priceType"])
	require.Len(t, got.Total, 1)
	assert.Equal(t, "recurring", got.Total[0]["priceType"])
	assert.InDelta(t, 120, got.Total[0]["amount"], 0.001)
	assert.NotContains(t, body, "oneTime")
}

func TestRest_EveryOrderItemCarriesItemPriceRecurringFirstAndOneTimeOnlyWithAFee(t *testing.T) {
	cart := `{"items":[
		{"offeringId":"a","quantity":1,"itemPrice":[{"priceType":"recurring","unitPrice":10,"currency":"EUR"}]},
		{"offeringId":"b","quantity":1,"itemPrice":[{"priceType":"recurring","unitPrice":20,"currency":"EUR"},
			{"priceType":"oneTime","unitPrice":5,"currency":"EUR"}]},
		{"offeringId":"c","quantity":3,"itemPrice":[{"priceType":"recurring","unitPrice":30,"currency":"EUR"}]},
		{"offeringId":"legacy","quantity":1}]}`
	uc := &fakeUC{order: domain.ProductOrder{ID: "o1", State: domain.StateAcknowledged, Cart: []byte(cart)}}

	_, body := get(t, rest(uc), handler.BasePath+"/o1")

	var got struct {
		Items []struct {
			ItemPrice []map[string]any `json:"itemPrice"`
		} `json:"productOrderItem"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	require.Len(t, got.Items, 4)
	wantTypes := [][]string{{"recurring"}, {"recurring", "oneTime"}, {"recurring"}}
	for i, item := range got.Items[:3] {
		require.NotEmpty(t, item.ItemPrice, "item %d has itemPrice", i)
		var types []string
		for _, p := range item.ItemPrice {
			types = append(types, p["priceType"].(string))
		}
		assert.Equal(t, wantTypes[i], types, "item %d: recurring first, oneTime only with a fee", i)
	}
	// an item stored before the cart always sent itemPrice stays without it: the read passes items through
	assert.Nil(t, got.Items[3].ItemPrice, "a legacy item without itemPrice stays without it")
	assert.NotContains(t, rawItem(t, body, 3), "itemPrice")
}

func rawItem(t *testing.T, body string, i int) string {
	t.Helper()
	var raw struct {
		Items []json.RawMessage `json:"productOrderItem"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &raw))
	require.Greater(t, len(raw.Items), i)
	return string(raw.Items[i])
}

func TestRest_AnOrderStoredWithoutACartTotalPriceOmitsOrderTotalPrice(t *testing.T) {
	uc := &fakeUC{order: domain.ProductOrder{ID: "o1", State: domain.StateAcknowledged, Cart: []byte(`{"items":[{"offeringId":"x","quantity":1}]}`)}}

	_, body := get(t, rest(uc), handler.BasePath+"/o1")

	assert.NotContains(t, body, "orderTotalPrice")
}

func TestRest_AnEmptyCartTotalPriceOmitsOrderTotalPrice(t *testing.T) {
	uc := &fakeUC{order: domain.ProductOrder{ID: "o1", State: domain.StateAcknowledged, Cart: []byte(`{"cartTotalPrice":[]}`)}}

	_, body := get(t, rest(uc), handler.BasePath+"/o1")

	assert.NotContains(t, body, "orderTotalPrice")
}

func TestRest_AHeldOrderWithAFeeAlsoCarriesIt(t *testing.T) {
	uc := &fakeUC{order: domain.ProductOrder{ID: "o1", State: domain.StateHeld, Cart: []byte(feeCart)}}

	_, body := get(t, rest(uc), handler.BasePath+"/o1")

	assert.Contains(t, body, `"orderTotalPrice"`)
	assert.Contains(t, body, `"note"`)
}

func TestHandleServiceOrderStateChanged_RecordsTheStateWithTheEventsLatestDate(t *testing.T) {
	order := "11111111-1111-1111-1111-111111111111"
	so := "22222222-2222-2222-2222-222222222222"
	cases := []struct {
		name   string
		body   string
		state  string
		reason string
		wantAt string
	}{
		{"acknowledged carries the order date", `{"id":"` + so + `","externalId":"` + order + `","state":"acknowledged","orderDate":"2026-12-02T09:00:00Z"}`,
			"acknowledged", "", "2026-12-02T09:00:00Z"},
		{"in progress carries the start date", `{"id":"` + so + `","externalId":"` + order + `","state":"inProgress","orderDate":"2026-12-02T09:00:00Z","startDate":"2026-12-02T09:05:00Z"}`,
			"inProgress", "", "2026-12-02T09:05:00Z"},
		{"completed", `{"id":"` + so + `","externalId":"` + order + `","state":"completed","orderDate":"2026-12-02T09:00:00Z","startDate":"2026-12-02T09:05:00Z","completionDate":"2026-12-02T09:10:00Z"}`,
			"completed", "", "2026-12-02T09:10:00Z"},
		{"failed has no date of its own: the reason is kept", `{"id":"` + so + `","externalId":"` + order + `","state":"failed","reason":"no capacity","orderDate":"2026-12-02T09:00:00Z","startDate":"2026-12-02T09:05:00Z"}`,
			"failed", "no capacity", "2026-12-02T09:05:00Z"},
		{"cancelled: the cancellation reason", `{"id":"` + so + `","externalId":"` + order + `","state":"cancelled","cancellationReason":"customer asked","orderDate":"2026-12-02T09:00:00Z","cancellationDate":"2026-12-02T09:01:00Z"}`,
			"cancelled", "customer asked", "2026-12-02T09:01:00Z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			uc := &fakeUC{}

			require.NoError(t, handler.NewOrderHandler(uc).HandleServiceOrderStateChanged(context.Background(), []byte(`{"serviceOrder":`+tc.body+`}`)))

			want, err := time.Parse(time.RFC3339, tc.wantAt)
			require.NoError(t, err)
			require.Len(t, uc.fulfils, 1)
			assert.Equal(t, domain.FulfilmentCommand{ServiceOrderID: so, OrderID: order, State: tc.state, Reason: tc.reason, At: want}, uc.fulfils[0])
		})
	}
}

// An event whose service order has nothing to fulfil (Service Ordering: no resource item; Order
// Decomposition: no service item) says so, and the command carries it.
func TestHandleServiceOrderStateChanged_CarriesNothingToFulfil(t *testing.T) {
	order := "11111111-1111-1111-1111-111111111111"
	so := "22222222-2222-2222-2222-222222222222"
	uc := &fakeUC{}
	body := `{"serviceOrder":{"id":"` + so + `","externalId":"` + order + `","state":"acknowledged","nothingToFulfil":true,"orderDate":"2026-12-02T09:00:00Z"}}`

	require.NoError(t, handler.NewOrderHandler(uc).HandleServiceOrderStateChanged(context.Background(), []byte(body)))

	require.Len(t, uc.fulfils, 1)
	assert.True(t, uc.fulfils[0].NothingToFulfil)
}

// A retry of a failed service order has its own externalId (<orderId>:retry:<ticketId>); the product
// order is the event's orderId, which wins over the externalId (docs/interfaces/service-ordering.json).
func TestHandleServiceOrderStateChanged_TheProductOrderIsTheOrderIDWhenTheEventHasOne(t *testing.T) {
	order := "11111111-1111-1111-1111-111111111111"
	so := "22222222-2222-2222-2222-222222222222"
	uc := &fakeUC{}
	body := `{"serviceOrder":{"id":"` + so + `","externalId":"` + order + `:retry:33333333-3333-3333-3333-333333333333","orderId":"` + order + `","state":"acknowledged","orderDate":"2026-12-02T09:00:00Z"}}`

	require.NoError(t, handler.NewOrderHandler(uc).HandleServiceOrderStateChanged(context.Background(), []byte(body)))

	require.Len(t, uc.fulfils, 1)
	assert.Equal(t, order, uc.fulfils[0].OrderID)
	assert.Equal(t, so, uc.fulfils[0].ServiceOrderID)
}

func TestHandleServiceOrderStateChanged_ErrorClassification(t *testing.T) {
	boom := errors.New("db down")
	cases := []struct {
		name      string
		payload   string
		err       error
		permanent bool
	}{
		{"not JSON", "{", nil, true},
		{"invalid event", `{"serviceOrder":{}}`, domain.ErrInvalidCommand, true},
		{"unknown product order", `{"serviceOrder":{"id":"s"}}`, domain.ErrNotFound, true},
		{"transient failure", `{"serviceOrder":{"id":"s"}}`, boom, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := handler.NewOrderHandler(&fakeUC{err: tc.err}).HandleServiceOrderStateChanged(context.Background(), []byte(tc.payload))

			require.Error(t, err)
			assert.Equal(t, tc.permanent, errors.Is(err, rabbitmq.ErrPermanent), "permanent: %v", err)
		})
	}
}

func TestRest_AnOrderShowsItsFulfilmentBesideItsOwnState(t *testing.T) {
	at := time.Date(2026, 12, 2, 9, 10, 0, 0, time.UTC)
	uc := &fakeUC{order: domain.ProductOrder{ID: "o1", State: domain.StateCompleted, CreatedAt: t0(),
		Fulfilment: &domain.Fulfilment{ServiceOrderID: "so1", State: domain.FulfilmentInProgress, At: at}}}

	_, body := get(t, rest(uc), handler.BasePath+"/o1")

	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	assert.Equal(t, "completed", got["state"], "the order's own state is untouched")
	assert.Equal(t, map[string]any{"serviceOrderId": "so1", "state": "inProgress", "fallout": false, "updatedAt": "2026-12-02T09:10:00Z"}, got["fulfilment"])
	assert.NotContains(t, got, "note")
}

func TestRest_AFulfilmentWithNothingToFulfilSaysSo(t *testing.T) {
	at := time.Date(2026, 12, 2, 9, 10, 0, 0, time.UTC)
	uc := &fakeUC{order: domain.ProductOrder{ID: "o1", State: domain.StateCompleted, CreatedAt: t0(),
		Fulfilment: &domain.Fulfilment{ServiceOrderID: "so1", State: domain.FulfilmentAcknowledged, NothingToFulfil: true, At: at}}}

	_, body := get(t, rest(uc), handler.BasePath+"/o1")

	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	assert.Equal(t, map[string]any{"serviceOrderId": "so1", "state": "acknowledged", "nothingToFulfil": true, "fallout": false, "updatedAt": "2026-12-02T09:10:00Z"}, got["fulfilment"])
}

func TestRest_AFailedFulfilmentIsFalloutWithANote(t *testing.T) {
	for reason, text := range map[string]string{"no capacity": "Fulfilment failed (fallout): no capacity", "": "Fulfilment failed (fallout)"} {
		uc := &fakeUC{order: domain.ProductOrder{ID: "o1", State: domain.StateCompleted, CreatedAt: t0(),
			Fulfilment: &domain.Fulfilment{ServiceOrderID: "so1", State: domain.FulfilmentFailed, Reason: reason, At: t0()}}}

		_, body := get(t, rest(uc), handler.BasePath+"/o1")

		var got struct {
			Fulfilment struct {
				Fallout bool   `json:"fallout"`
				Reason  string `json:"reason"`
			} `json:"fulfilment"`
			Note []map[string]string `json:"note"`
		}
		require.NoError(t, json.Unmarshal([]byte(body), &got))
		assert.True(t, got.Fulfilment.Fallout)
		assert.Equal(t, reason, got.Fulfilment.Reason)
		assert.Equal(t, []map[string]string{{"author": "service-ordering", "text": text}}, got.Note)
	}
}

func TestRest_AnOrderWithoutFulfilmentHasNone(t *testing.T) {
	_, body := get(t, rest(&fakeUC{order: domain.ProductOrder{ID: "o1", State: domain.StateAcknowledged, CreatedAt: t0()}}), handler.BasePath+"/o1")

	assert.NotContains(t, body, "fulfilment")
}

func t0() time.Time { return time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC) }

func post(t *testing.T, h http.Handler, path, body string, headers map[string]string) (*http.Response, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if _, ok := headers["Authorization"]; !ok {
		req.Header.Set("Authorization", "Bearer "+tokOperator)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	out, err := io.ReadAll(rec.Result().Body)
	require.NoError(t, err)
	return rec.Result(), string(out)
}

func TestRest_CancelProductOrderIsTMF622AndCarriesTheCallersIdentity(t *testing.T) {
	uc := &fakeUC{}
	h := rest(uc)

	resp, body := post(t, h, handler.CancelPath,
		`{"productOrder":{"id":"o1"},"cancellationReason":"moved","requestedCancellationDate":"2026-12-25T10:00:00Z"}`,
		map[string]string{rabbitmq.HeaderUserID: "spoofed", rabbitmq.HeaderCorrelationID: "corr-1"})

	assert.Equal(t, http.StatusCreated, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &out))
	_, err := uuid.Parse(out["id"].(string))
	require.NoError(t, err)
	delete(out, "id")
	assert.Equal(t, map[string]any{
		"state": "done", "cancellationReason": "moved", "requestedCancellationDate": "2026-12-25T10:00:00Z",
		"productOrder": map[string]any{"id": "o1", "href": handler.BasePath + "/o1"}, "@type": "CancelProductOrder",
	}, out)
	assert.Equal(t, []domain.CancelRequest{{OrderID: "o1", Reason: "moved"}}, uc.requests)
	assert.Equal(t, "op-1", uc.requested[0].Value(rabbitmq.ContextKeyUserID), "the audit user is the token's subject, not the X-User-ID header")
	assert.Equal(t, "corr-1", uc.requested[0].Value(rabbitmq.ContextKeyCorrelationID))
}

func TestRest_CancelProductOrderWithoutOptionalFields(t *testing.T) {
	uc := &fakeUC{}
	resp, body := post(t, rest(uc), handler.CancelPath, `{"productOrder":{"id":"o1"}}`, nil)

	assert.Equal(t, http.StatusCreated, resp.StatusCode)
	assert.NotContains(t, body, "cancellationReason")
	assert.NotContains(t, body, "requestedCancellationDate")
	assert.Nil(t, uc.requested[0].Value(rabbitmq.ContextKeyCorrelationID))
}

func TestRest_CancelProductOrderRejectsABadRequestWithoutCancelling(t *testing.T) {
	for name, body := range map[string]string{
		"not JSON": `nope`, "no productOrder": `{}`, "empty id": `{"productOrder":{"id":""}}`,
		"bad date": `{"productOrder":{"id":"o1"},"requestedCancellationDate":"yesterday"}`,
	} {
		t.Run(name, func(t *testing.T) {
			uc := &fakeUC{}
			resp, out := post(t, rest(uc), handler.CancelPath, body, nil)

			assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			assert.Contains(t, out, `"code":"badRequest"`)
			assert.Empty(t, uc.requests)
		})
	}
}

func TestRest_CancelProductOrderMapsTheOutcomes(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrNotFound, http.StatusNotFound, "notFound"},
		{fmt.Errorf("%w: it is held", domain.ErrNotCancellable), http.StatusConflict, "conflict"},
		{errors.New("boom"), http.StatusInternalServerError, "internalError"},
	} {
		resp, out := post(t, rest(&fakeUC{err: tc.err}), handler.CancelPath, `{"productOrder":{"id":"o1"}}`, nil)
		assert.Equal(t, tc.status, resp.StatusCode)
		assert.Contains(t, out, `"code":"`+tc.code+`"`)
	}
	_, out := post(t, rest(&fakeUC{err: fmt.Errorf("%w: it is held", domain.ErrNotCancellable)}), handler.CancelPath, `{"productOrder":{"id":"o1"}}`, nil)
	assert.Contains(t, out, "it is held", "the reason tells why the cancel does not apply")
}

func TestHandleWorkOrderCompleted_RecordsTheVisit(t *testing.T) {
	uc := &fakeUC{}
	body := `{"workOrder":{"id":"22222222-2222-2222-2222-222222222222","state":"completed","type":"installation",` +
		`"appointmentId":"33333333-3333-3333-3333-333333333333","technicianId":"TECH-001",` +
		`"productOrderId":"11111111-1111-1111-1111-111111111111","completionDate":"2026-12-03T10:00:00Z"}}`

	require.NoError(t, handler.NewOrderHandler(uc).HandleWorkOrderCompleted(context.Background(), []byte(body)))

	want, err := time.Parse(time.RFC3339, "2026-12-03T10:00:00Z")
	require.NoError(t, err)
	assert.Equal(t, []domain.InstallationCommand{{
		WorkOrderID: "22222222-2222-2222-2222-222222222222", AppointmentID: "33333333-3333-3333-3333-333333333333",
		OrderID: "11111111-1111-1111-1111-111111111111", State: "completed", CompletedAt: want,
	}}, uc.installs)
}

func TestHandleWorkOrderCompleted_ErrorClassification(t *testing.T) {
	boom := errors.New("db down")
	cases := []struct {
		name      string
		payload   string
		err       error
		permanent bool
	}{
		{"not JSON", "{", nil, true},
		{"invalid event", `{"workOrder":{}}`, domain.ErrInvalidCommand, true},
		{"unknown product order", `{"workOrder":{"id":"w"}}`, domain.ErrNotFound, true},
		{"transient failure", `{"workOrder":{"id":"w"}}`, boom, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := handler.NewOrderHandler(&fakeUC{err: tc.err}).HandleWorkOrderCompleted(context.Background(), []byte(tc.payload))

			require.Error(t, err)
			assert.Equal(t, tc.permanent, errors.Is(err, rabbitmq.ErrPermanent), "permanent: %v", err)
		})
	}
}

func TestRest_AnOrderShowsItsInstallation(t *testing.T) {
	at := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	uc := &fakeUC{order: domain.ProductOrder{ID: "o1", State: domain.StateCompleted, CreatedAt: t0(),
		Installation: &domain.Installation{WorkOrderID: "wo1", CompletedAt: at}}}

	_, body := get(t, rest(uc), handler.BasePath+"/o1")

	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	assert.Equal(t, "completed", got["state"], "the order's own state is untouched")
	assert.Equal(t, map[string]any{"workOrderId": "wo1", "completedAt": "2026-12-03T10:00:00Z"}, got["installation"])

	uc.order.Installation = nil
	_, body = get(t, rest(uc), handler.BasePath+"/o1")
	assert.NotContains(t, body, "installation")
}
