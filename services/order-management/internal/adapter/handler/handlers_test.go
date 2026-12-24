package handler_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/adapter/handler"
	"tmf/services/order-management/internal/core/domain"
)

type fakeUC struct {
	cmds      []domain.CreateCommand
	err       error
	order     domain.ProductOrder
	orders    []domain.ProductOrder
	offset    int
	limit     int
	listErr   error
	cancels   []domain.CancelCommand
	completes []domain.CompleteCommand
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

func (f *fakeUC) ListOrders(_ context.Context, offset, limit int) ([]domain.ProductOrder, error) {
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

func get(t *testing.T, h http.Handler, path string) (*http.Response, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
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

	resp, body := get(t, handler.NewRestHandler(uc).Handler(), handler.BasePath+"/o1")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	assert.JSONEq(t, `{"id":"o1","href":"`+handler.BasePath+`/o1","externalId":"s1","state":"acknowledged",
		"orderDate":"2026-12-01T10:00:00Z","cartId":"c1","relatedParty":[{"id":"u1","role":"customer"}],
		"productOrderItem":[{"offeringId":"x","quantity":2}],"@type":"ProductOrder"}`, body)
}

func TestRest_GetOrderWithoutCustomerOrItems(t *testing.T) {
	uc := &fakeUC{order: domain.ProductOrder{ID: "o1", SagaID: "s1", State: "acknowledged", Cart: []byte(`{}`)}}

	_, body := get(t, handler.NewRestHandler(uc).Handler(), handler.BasePath+"/o1")

	assert.NotContains(t, body, "relatedParty")
	assert.NotContains(t, body, "productOrderItem")
}

func TestRest_GetOrderFailures(t *testing.T) {
	h := func(err error) http.Handler { return handler.NewRestHandler(&fakeUC{err: err}).Handler() }

	resp, body := get(t, h(domain.ErrNotFound), handler.BasePath+"/o1")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.JSONEq(t, `{"code":"notFound","reason":"order not found"}`, body)

	resp, body = get(t, h(errors.New("db password leaked")), handler.BasePath+"/o1")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.NotContains(t, body, "leaked")
}

func TestRest_ListOrdersPagesAndCounts(t *testing.T) {
	uc := &fakeUC{orders: []domain.ProductOrder{{ID: "a", Cart: []byte(`{}`)}, {ID: "b", Cart: []byte(`{}`)}}}
	h := handler.NewRestHandler(uc).Handler()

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

func TestRest_ListOrdersRejectsBadPaging(t *testing.T) {
	h := handler.NewRestHandler(&fakeUC{}).Handler()
	for _, q := range []string{"offset=-1", "offset=x", "limit=0", "limit=501", "limit=x"} {
		resp, _ := get(t, h, handler.BasePath+"?"+q)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, q)
	}
}

func TestRest_ListOrdersFailure(t *testing.T) {
	resp, _ := get(t, handler.NewRestHandler(&fakeUC{listErr: errors.New("x")}).Handler(), handler.BasePath)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

func TestRest_UnknownPathIsAJSON404(t *testing.T) {
	resp, body := get(t, handler.NewRestHandler(&fakeUC{}).Handler(), "/nope")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.JSONEq(t, `{"code":"notFound","reason":"no such resource"}`, body)
}

type failingWriter struct{ header http.Header }

func (w *failingWriter) Header() http.Header       { return w.header }
func (w *failingWriter) WriteHeader(int)           {}
func (w *failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestRest_ABrokenConnectionIsLoggedNotFatal(t *testing.T) {
	h := handler.NewRestHandler(&fakeUC{orders: nil}).Handler()
	assert.NotPanics(t, func() {
		h.ServeHTTP(&failingWriter{header: http.Header{}}, httptest.NewRequest(http.MethodGet, handler.BasePath, nil))
	})
}
