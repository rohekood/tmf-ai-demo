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
	"tmf/services/product-inventory/internal/adapter/handler"
	"tmf/services/product-inventory/internal/core/domain"
)

type fakeUC struct {
	events   []domain.OrderCompletedEvent
	err      error
	product  domain.Product
	products []domain.Product
	customer string
	offset   int
	limit    int
	listErr  error
	total    int
}

func (f *fakeUC) OrderCompleted(_ context.Context, e domain.OrderCompletedEvent) error {
	f.events = append(f.events, e)
	return f.err
}

func (f *fakeUC) GetProduct(context.Context, string) (domain.Product, error) {
	return f.product, f.err
}

func (f *fakeUC) ListProducts(_ context.Context, customer string, offset, limit int) ([]domain.Product, int, error) {
	f.customer, f.offset, f.limit = customer, offset, limit
	return f.products, f.total, f.listErr
}

func (f *fakeUC) ReconcilePending(context.Context, int) (int, error) { return 0, nil }

func TestHandleSagaStatusChanged_PassesTheEventToTheUseCase(t *testing.T) {
	uc := &fakeUC{}

	require.NoError(t, handler.NewEventHandler(uc).HandleSagaStatusChanged(context.Background(),
		[]byte(`{"sagaId":"s1","cartId":"c1","status":"COMPLETED","currentStep":"ORDER_CREATION","orderId":"o1"}`)))

	assert.Equal(t, []domain.OrderCompletedEvent{{SagaID: "s1", OrderID: "o1", Status: "COMPLETED"}}, uc.events)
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
		{"invalid event", `{"status":"COMPLETED"}`, domain.ErrInvalidEvent, true},
		{"unknown order", `{"status":"COMPLETED"}`, domain.ErrOrderNotFound, true},
		{"transient failure", `{"status":"COMPLETED"}`, boom, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := handler.NewEventHandler(&fakeUC{err: tc.err}).HandleSagaStatusChanged(context.Background(), []byte(tc.payload))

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

func TestRest_GetProductIsTMF637(t *testing.T) {
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	uc := &fakeUC{product: domain.Product{
		ID: "p1", OrderID: "o1", OrderItemID: "i1", CustomerID: "u1", OfferingID: "off", Quantity: 2,
		Status: domain.StatusCreated, CreatedAt: created,
	}}

	resp, body := get(t, handler.NewRestHandler(uc).Handler(), handler.BasePath+"/p1")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	assert.JSONEq(t, `{"id":"p1","href":"`+handler.BasePath+`/p1","status":"created","creationDate":"2026-12-01T10:00:00Z",
		"productOffering":{"id":"off"},"relatedParty":[{"id":"u1","role":"customer"}],
		"productOrderItem":[{"productOrderId":"o1","orderItemId":"i1"}],
		"productCharacteristic":[{"name":"quantity","value":2}],"@type":"Product"}`, body)
}

func TestRest_GetProductWithoutCustomerOrOffering(t *testing.T) {
	uc := &fakeUC{product: domain.Product{ID: "p1", Status: "created"}}

	_, body := get(t, handler.NewRestHandler(uc).Handler(), handler.BasePath+"/p1")

	assert.NotContains(t, body, "relatedParty")
	assert.NotContains(t, body, "productOffering")
}

func TestRest_GetProductFailures(t *testing.T) {
	h := func(err error) http.Handler { return handler.NewRestHandler(&fakeUC{err: err}).Handler() }

	resp, body := get(t, h(domain.ErrNotFound), handler.BasePath+"/p1")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.JSONEq(t, `{"code":"notFound","reason":"product not found"}`, body)

	resp, body = get(t, h(errors.New("db password leaked")), handler.BasePath+"/p1")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.NotContains(t, body, "leaked")
}

func TestRest_ListProductsPagesFiltersAndCounts(t *testing.T) {
	uc := &fakeUC{products: []domain.Product{{ID: "a"}, {ID: "b"}}, total: 7}
	h := handler.NewRestHandler(uc).Handler()

	resp, body := get(t, h, handler.BasePath)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "2", resp.Header.Get("X-Result-Count"), "the size of this page")
	assert.Equal(t, "7", resp.Header.Get("X-Total-Count"), "every match")
	assert.Contains(t, body, `"id":"a"`)
	assert.Equal(t, "", uc.customer)
	assert.Equal(t, 0, uc.offset)
	assert.Equal(t, 100, uc.limit)

	_, _ = get(t, h, handler.BasePath+"?offset=5&limit=7&relatedParty.id=cust-1")
	assert.Equal(t, 5, uc.offset)
	assert.Equal(t, 7, uc.limit)
	assert.Equal(t, "cust-1", uc.customer)
}

func TestRest_GetProductScopedToACustomer(t *testing.T) {
	uc := &fakeUC{product: domain.Product{ID: "p1", CustomerID: "u1", Status: "created"}}
	h := handler.NewRestHandler(uc).Handler()

	resp, body := get(t, h, handler.BasePath+"/p1?relatedParty.id=u1")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, `"id":"p1"`)

	resp, body = get(t, h, handler.BasePath+"/p1?relatedParty.id=other")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.JSONEq(t, `{"code":"notFound","reason":"product not found"}`, body)

	uc.product.CustomerID = ""
	resp, _ = get(t, h, handler.BasePath+"/p1?relatedParty.id=u1")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	resp, _ = get(t, h, handler.BasePath+"/p1?relatedParty.id=")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestRest_GetProductScopeKeepsAnUnderlyingError(t *testing.T) {
	h := handler.NewRestHandler(&fakeUC{err: errors.New("db")}).Handler()
	resp, _ := get(t, h, handler.BasePath+"/p1?relatedParty.id=u1")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

func TestRest_ListProductsRefusesAnEmptyCustomerFilter(t *testing.T) {
	uc := &fakeUC{products: []domain.Product{{ID: "a", CustomerID: "other"}}}
	resp, body := get(t, handler.NewRestHandler(uc).Handler(), handler.BasePath+"?relatedParty.id=")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.NotContains(t, body, `"id":"a"`)
}

func TestRest_ListProductsRejectsBadPaging(t *testing.T) {
	h := handler.NewRestHandler(&fakeUC{}).Handler()
	for _, q := range []string{"offset=-1", "offset=x", "limit=0", "limit=501", "limit=x"} {
		resp, _ := get(t, h, handler.BasePath+"?"+q)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, q)
	}
}

func TestRest_ListProductsFailure(t *testing.T) {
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
	h := handler.NewRestHandler(&fakeUC{}).Handler()
	assert.NotPanics(t, func() {
		h.ServeHTTP(&failingWriter{header: http.Header{}}, httptest.NewRequest(http.MethodGet, handler.BasePath, nil))
	})
}
