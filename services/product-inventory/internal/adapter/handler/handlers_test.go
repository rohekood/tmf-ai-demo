package handler_test

import (
	"bytes"
	"context"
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

	"tmf/pkg/apiauth"
	"tmf/pkg/rabbitmq"
	"tmf/services/product-inventory/internal/adapter/handler"
	"tmf/services/product-inventory/internal/core/domain"
	"tmf/services/product-inventory/internal/core/ports"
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
	ends     []domain.TerminationRequestedEvent
	erased   []string
}

func (f *fakeUC) EraseCustomer(_ context.Context, id string) error {
	f.erased = append(f.erased, id)
	return f.err
}

func (f *fakeUC) TerminationRequested(_ context.Context, e domain.TerminationRequestedEvent) error {
	f.ends = append(f.ends, e)
	return f.err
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

func TestHandleOrderCompleted_PassesTheEventToTheUseCase(t *testing.T) {
	uc := &fakeUC{}

	require.NoError(t, handler.NewEventHandler(uc).HandleOrderCompleted(context.Background(),
		[]byte(`{"sagaId":"s1","orderId":"o1","cartId":"c1","customerId":"cust-1","items":[{"id":"i1","offeringId":"off"}]}`)))

	require.Len(t, uc.events, 1)
	evt := uc.events[0]
	assert.Equal(t, "s1", evt.SagaID)
	assert.Equal(t, "o1", evt.OrderID)
	assert.Equal(t, "cust-1", evt.CustomerID)
	assert.JSONEq(t, `[{"id":"i1","offeringId":"off"}]`, string(evt.Items))
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestHandleOrderCompleted_AnEmptyCustomerIsAcceptedAndWarned(t *testing.T) {
	buf := captureLog(t)
	uc := &fakeUC{}

	require.NoError(t, handler.NewEventHandler(uc).HandleOrderCompleted(context.Background(),
		[]byte(`{"sagaId":"s1","orderId":"o1","items":[]}`)))

	require.Len(t, uc.events, 1)
	assert.Equal(t, "", uc.events[0].CustomerID)
	assert.Contains(t, buf.String(), `"level":"WARN"`)
	assert.Contains(t, buf.String(), `"orderId":"o1"`)
	assert.Contains(t, buf.String(), `"sagaId":"s1"`)
}

func TestHandleOrderCompleted_ACustomerIsNotWarned(t *testing.T) {
	buf := captureLog(t)

	require.NoError(t, handler.NewEventHandler(&fakeUC{}).HandleOrderCompleted(context.Background(),
		[]byte(`{"orderId":"o1","customerId":"c"}`)))

	assert.Empty(t, buf.String())
}

func TestHandleOrderCompleted_ARejectedEventWithoutCustomerIsNotWarned(t *testing.T) {
	for name, ucErr := range map[string]error{"invalid": domain.ErrInvalidEvent, "transient": errors.New("db down")} {
		t.Run(name, func(t *testing.T) {
			buf := captureLog(t)

			err := handler.NewEventHandler(&fakeUC{err: ucErr}).HandleOrderCompleted(context.Background(),
				[]byte(`{"orderId":"o1"}`))

			require.Error(t, err)
			assert.Empty(t, buf.String())
		})
	}
}

func TestHandleOrderCompleted_ErrorClassification(t *testing.T) {
	boom := errors.New("db down")
	cases := []struct {
		name      string
		payload   string
		err       error
		permanent bool
	}{
		{"not JSON", "{", nil, true},
		{"invalid event", `{"orderId":"x"}`, domain.ErrInvalidEvent, true},
		{"transient failure", `{"orderId":"x"}`, boom, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := handler.NewEventHandler(&fakeUC{err: tc.err}).HandleOrderCompleted(context.Background(), []byte(tc.payload))

			require.Error(t, err)
			assert.Equal(t, tc.permanent, errors.Is(err, rabbitmq.ErrPermanent), "permanent: %v", err)
		})
	}
}

// The tokens the REST tests present: an operator, and two customers with the customer scope.
// fakeAuth stands in for the JWT validation (pkg/apiauth, tested there and end to end in
// cmd/server) so these tests are about what each scope allows.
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
	tokOperator: {Subject: "op-1", Scopes: []string{handler.ScopeReadAny}},
	tokCustomer: {Subject: "auth0|u1", CustomerID: "cust-1", Scopes: []string{handler.ScopeRead}},
	tokOther:    {Subject: "auth0|u2", CustomerID: "cust-2", Scopes: []string{handler.ScopeRead}},
}

func rest(uc ports.ProductUseCase) http.Handler {
	return handler.NewRestHandler(uc, testAuth).Handler()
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

func TestRest_GetProductIsTMF637(t *testing.T) {
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	uc := &fakeUC{product: domain.Product{
		ID: "p1", OrderID: "o1", OrderItemID: "i1", CustomerID: "u1", OfferingID: "off", Quantity: 2,
		Status: domain.StatusCreated, CreatedAt: created,
	}}

	resp, body := get(t, rest(uc), handler.BasePath+"/p1")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	assert.JSONEq(t, `{"id":"p1","href":"`+handler.BasePath+`/p1","status":"created","creationDate":"2026-12-01T10:00:00Z",
		"productOffering":{"id":"off"},"relatedParty":[{"id":"u1","role":"customer"}],
		"productOrderItem":[{"productOrderId":"o1","orderItemId":"i1"}],
		"productCharacteristic":[{"name":"quantity","value":2}],"@type":"Product"}`, body)
}

func TestRest_GetProductWithoutCustomerOrOffering(t *testing.T) {
	uc := &fakeUC{product: domain.Product{ID: "p1", Status: "created"}}

	_, body := get(t, rest(uc), handler.BasePath+"/p1")

	assert.NotContains(t, body, "relatedParty")
	assert.NotContains(t, body, "productOffering")
}

func TestRest_GetProductFailures(t *testing.T) {
	h := func(err error) http.Handler { return rest(&fakeUC{err: err}) }

	resp, body := get(t, h(domain.ErrNotFound), handler.BasePath+"/p1")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.JSONEq(t, `{"code":"notFound","reason":"product not found"}`, body)

	resp, body = get(t, h(errors.New("db password leaked")), handler.BasePath+"/p1")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.NotContains(t, body, "leaked")
}

func TestRest_ListProductsPagesFiltersAndCounts(t *testing.T) {
	uc := &fakeUC{products: []domain.Product{{ID: "a"}, {ID: "b"}}, total: 7}
	h := rest(uc)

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
	h := rest(uc)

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
	h := rest(&fakeUC{err: errors.New("db")})
	resp, _ := get(t, h, handler.BasePath+"/p1?relatedParty.id=u1")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

func TestRest_ListProductsRefusesAnEmptyCustomerFilter(t *testing.T) {
	uc := &fakeUC{products: []domain.Product{{ID: "a", CustomerID: "other"}}}
	resp, body := get(t, rest(uc), handler.BasePath+"?relatedParty.id=")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.NotContains(t, body, `"id":"a"`)
}

func TestRest_ListProductsRejectsBadPaging(t *testing.T) {
	h := rest(&fakeUC{})
	for _, q := range []string{"offset=-1", "offset=x", "limit=0", "limit=501", "limit=x"} {
		resp, _ := get(t, h, handler.BasePath+"?"+q)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, q)
	}
}

func TestRest_ListProductsFailure(t *testing.T) {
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
	h := rest(&fakeUC{})
	req := httptest.NewRequest(http.MethodGet, handler.BasePath, nil)
	req.Header.Set("Authorization", "Bearer "+tokOperator)
	assert.NotPanics(t, func() { h.ServeHTTP(&failingWriter{header: http.Header{}}, req) })
}

func TestHandleTerminationRequested_PassesTheEventToTheUseCase(t *testing.T) {
	uc := &fakeUC{}
	payload := []byte(`{"orderId":"o1","customerId":"c1","terminationDate":"2026-12-28T10:00:00Z","items":[{"action":"delete"}]}`)

	require.NoError(t, handler.NewEventHandler(uc).HandleTerminationRequested(context.Background(), payload))

	require.Len(t, uc.ends, 1)
	assert.Equal(t, "o1", uc.ends[0].OrderID)
	assert.Equal(t, "c1", uc.ends[0].CustomerID)
	assert.True(t, uc.ends[0].Date.Equal(time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)))
	assert.JSONEq(t, `[{"action":"delete"}]`, string(uc.ends[0].Items))
}

func TestHandleTerminationRequested_ErrorClassification(t *testing.T) {
	boom := errors.New("db down")
	for name, tc := range map[string]struct {
		payload   string
		err       error
		permanent bool
	}{
		"not JSON":        {"{", nil, true},
		"invalid event":   {`{}`, domain.ErrInvalidEvent, true},
		"unknown product": {`{}`, domain.ErrNotFound, true},
		"transient":       {`{}`, boom, false},
	} {
		err := handler.NewEventHandler(&fakeUC{err: tc.err}).HandleTerminationRequested(context.Background(), []byte(tc.payload))
		require.Error(t, err, name)
		assert.Equal(t, tc.permanent, errors.Is(err, rabbitmq.ErrPermanent), name)
	}
}

func TestRest_AnEndedProductShowsItsTerminationDate(t *testing.T) {
	ended := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	uc := &fakeUC{product: domain.Product{ID: "p1", Status: domain.StatusTerminated, TerminationDate: &ended}}

	_, body := get(t, rest(uc), handler.BasePath+"/p1")

	assert.Contains(t, body, `"status":"terminated"`)
	assert.Contains(t, body, `"terminationDate":"2026-12-28T10:00:00Z"`)
}

func TestHandleCustomerDeleted_ErasesTheCustomerOfTheBody(t *testing.T) {
	uc := &fakeUC{}

	require.NoError(t, handler.NewEventHandler(uc).HandleCustomerDeleted(context.Background(), []byte(`{"id":"cust-1","extra":1}`)))

	assert.Equal(t, []string{"cust-1"}, uc.erased)
}

func TestHandleCustomerDeleted_AMalformedBodyIsDeadLetteredWithoutRetries(t *testing.T) {
	for name, payload := range map[string]string{
		"not json": `nope`, "not an object": `[]`, "id not a string": `{"id":7}`, "blank id": `{"id":"  "}`,
		"missing id": `{}`, "too long": `{"id":"` + strings.Repeat("x", 256) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			uc := &fakeUC{}
			err := handler.NewEventHandler(uc).HandleCustomerDeleted(context.Background(), []byte(payload))
			assert.True(t, rabbitmq.IsPermanent(err), "got %v", err)
			assert.Empty(t, uc.erased)
		})
	}
}

func TestHandleCustomerDeleted_AFailureIsRetried(t *testing.T) {
	boom := errors.New("db down")
	err := handler.NewEventHandler(&fakeUC{err: boom}).HandleCustomerDeleted(context.Background(), []byte(`{"id":"c"}`))
	assert.Equal(t, boom, err)
	assert.False(t, rabbitmq.IsPermanent(err), "a database failure is never dead-lettered at once")
}
