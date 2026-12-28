package handler_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/service-inventory/internal/adapter/handler"
	"tmf/services/service-inventory/internal/core/domain"
)

type fakeUC struct {
	events  []domain.ServiceOrderEvent
	cancels []domain.ProductOrderCancelledEvent
	err     error
	service domain.Service
	list    []domain.Service
	filter  domain.Filter
	offset  int
	limit   int
	listErr error
	total   int
}

func (f *fakeUC) ServiceOrderStateChanged(_ context.Context, e domain.ServiceOrderEvent) error {
	f.events = append(f.events, e)
	return f.err
}

func (f *fakeUC) ProductOrderCancelled(_ context.Context, e domain.ProductOrderCancelledEvent) error {
	f.cancels = append(f.cancels, e)
	return f.err
}

func (f *fakeUC) GetService(context.Context, string) (domain.Service, error) {
	return f.service, f.err
}

func (f *fakeUC) ListServices(_ context.Context, flt domain.Filter, offset, limit int) ([]domain.Service, int, error) {
	f.filter, f.offset, f.limit = flt, offset, limit
	return f.list, f.total, f.listErr
}

const completedEvent = `{"serviceOrder":{"id":"so1","externalId":"po1","orderId":"po1","sagaId":"s1","customerId":"cust-1","state":"completed",
	"previousState":"inProgress","serviceOrderItem":[
	{"id":"1","action":"add","state":"completed","service":{"serviceSpecification":{"id":"CFS_HSI","@referredType":"CustomerFacingServiceSpecification"}}},
	{"id":"2","action":"add","state":"completed","service":{"serviceSpecification":{"id":"RFS_GPON"}}}]}}`

func TestHandleStateChanged_PassesTheEventToTheUseCase(t *testing.T) {
	uc := &fakeUC{}

	require.NoError(t, handler.NewEventHandler(uc).HandleServiceOrderStateChanged(context.Background(), []byte(completedEvent)))

	require.Len(t, uc.events, 1)
	assert.Equal(t, domain.ServiceOrderEvent{
		ServiceOrderID: "so1", ProductOrderID: "po1", SagaID: "s1", CustomerID: "cust-1", State: "completed",
		Items: []domain.ServiceOrderItem{
			{ID: "1", Action: "add", SpecificationID: "CFS_HSI"},
			{ID: "2", Action: "add", SpecificationID: "RFS_GPON"},
		},
	}, uc.events[0])
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func TestHandleStateChanged_ACompletedOrderWithoutACustomerIsAcceptedAndWarned(t *testing.T) {
	buf := captureLog(t)
	uc := &fakeUC{}

	require.NoError(t, handler.NewEventHandler(uc).HandleServiceOrderStateChanged(context.Background(),
		[]byte(`{"serviceOrder":{"id":"so1","sagaId":"s1","state":"completed","serviceOrderItem":[]}}`)))

	require.Len(t, uc.events, 1)
	assert.Equal(t, "", uc.events[0].CustomerID)
	assert.Contains(t, buf.String(), `"level":"WARN"`)
	assert.Contains(t, buf.String(), `"serviceOrderId":"so1"`)
	assert.Contains(t, buf.String(), `"sagaId":"s1"`)
}

func TestHandleStateChanged_NothingToWarnAbout(t *testing.T) {
	cases := map[string]struct {
		payload string
		err     error
	}{
		"a customer":                 {`{"serviceOrder":{"id":"so1","state":"completed","customerId":"c"}}`, nil},
		"another state, no customer": {`{"serviceOrder":{"id":"so1","state":"inProgress"}}`, nil},
		"invalid event":              {`{"serviceOrder":{"id":"so1","state":"completed"}}`, domain.ErrInvalidEvent},
		"transient failure":          {`{"serviceOrder":{"id":"so1","state":"completed"}}`, errors.New("db down")},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			buf := captureLog(t)

			_ = handler.NewEventHandler(&fakeUC{err: tc.err}).HandleServiceOrderStateChanged(context.Background(), []byte(tc.payload))

			assert.Empty(t, buf.String())
		})
	}
}

func TestHandleStateChanged_ErrorClassification(t *testing.T) {
	boom := errors.New("db down")
	cases := []struct {
		name      string
		payload   string
		err       error
		permanent bool
	}{
		{"not JSON", "{", nil, true},
		{"invalid event", `{"serviceOrder":{"id":"x","state":"completed"}}`, domain.ErrInvalidEvent, true},
		{"transient failure", `{"serviceOrder":{"id":"x","state":"completed"}}`, boom, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := handler.NewEventHandler(&fakeUC{err: tc.err}).HandleServiceOrderStateChanged(context.Background(), []byte(tc.payload))

			require.Error(t, err)
			assert.Equal(t, tc.permanent, errors.Is(err, rabbitmq.ErrPermanent), "permanent: %v", err)
		})
	}
}

func TestHandleProductOrderCancelled_PassesTheOrderAndResult(t *testing.T) {
	uc := &fakeUC{}

	require.NoError(t, handler.NewEventHandler(uc).HandleProductOrderCancelled(context.Background(),
		[]byte(`{"sagaId":"s","orderId":"po1","customerId":"c","result":"cancelled","reason":"changed my mind"}`)))

	assert.Equal(t, []domain.ProductOrderCancelledEvent{{OrderID: "po1", Result: "cancelled"}}, uc.cancels)
}

func TestHandleProductOrderCancelled_ErrorClassification(t *testing.T) {
	boom := errors.New("db down")
	cases := []struct {
		name      string
		payload   string
		err       error
		permanent bool
	}{
		{"not JSON", "{", nil, true},
		{"invalid event", `{"result":"cancelled"}`, domain.ErrInvalidEvent, true},
		{"transient failure", `{"orderId":"po","result":"cancelled"}`, boom, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := handler.NewEventHandler(&fakeUC{err: tc.err}).HandleProductOrderCancelled(context.Background(), []byte(tc.payload))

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

func TestRest_GetServiceIsTMF638(t *testing.T) {
	created := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	uc := &fakeUC{service: domain.Service{
		ID: "s1", ServiceOrderID: "so1", ServiceOrderItemID: "1", ProductOrderID: "po1", CustomerID: "u1",
		SpecificationID: "CFS_HSI", State: domain.StateActive, CreatedAt: created,
	}}

	resp, body := get(t, handler.NewRestHandler(uc).Handler(), handler.BasePath+"/s1")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	assert.JSONEq(t, `{"id":"s1","href":"`+handler.BasePath+`/s1","state":"active","startDate":"2026-12-01T10:00:00Z",
		"serviceSpecification":{"id":"CFS_HSI"},"relatedParty":[{"id":"u1","role":"customer"}],
		"serviceOrderItem":[{"serviceOrderId":"so1","itemId":"1","itemAction":"add"}],"@type":"Service"}`, body)
}

func TestRest_GetServiceWithoutCustomerOrSpecification(t *testing.T) {
	uc := &fakeUC{service: domain.Service{ID: "s1", State: "active"}}

	_, body := get(t, handler.NewRestHandler(uc).Handler(), handler.BasePath+"/s1")

	assert.NotContains(t, body, "relatedParty")
	assert.NotContains(t, body, "serviceSpecification")
}

func TestRest_GetServiceFailures(t *testing.T) {
	h := func(err error) http.Handler { return handler.NewRestHandler(&fakeUC{err: err}).Handler() }

	resp, body := get(t, h(domain.ErrNotFound), handler.BasePath+"/s1")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.JSONEq(t, `{"code":"notFound","reason":"service not found"}`, body)

	resp, body = get(t, h(errors.New("db password leaked")), handler.BasePath+"/s1")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.NotContains(t, body, "leaked")
}

func TestRest_ListServicesPagesFiltersAndCounts(t *testing.T) {
	uc := &fakeUC{list: []domain.Service{{ID: "a"}, {ID: "b"}}, total: 7}
	h := handler.NewRestHandler(uc).Handler()

	resp, body := get(t, h, handler.BasePath)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "2", resp.Header.Get("X-Result-Count"), "the size of this page")
	assert.Equal(t, "7", resp.Header.Get("X-Total-Count"), "every match")
	assert.Contains(t, body, `"id":"a"`)
	assert.Equal(t, domain.Filter{}, uc.filter, "no filter by default")
	assert.Equal(t, 0, uc.offset)
	assert.Equal(t, 100, uc.limit, "a bounded default page")

	_, _ = get(t, h, handler.BasePath+"?offset=5&limit=7&relatedParty.id=cust-1&state=active")
	assert.Equal(t, 5, uc.offset)
	assert.Equal(t, 7, uc.limit)
	assert.Equal(t, domain.Filter{CustomerID: "cust-1", State: "active"}, uc.filter)

	_, _ = get(t, h, handler.BasePath+"?state=terminated")
	assert.Equal(t, domain.Filter{State: "terminated"}, uc.filter, "the state filter alone")
}

func TestRest_GetServiceScopedToACustomer(t *testing.T) {
	uc := &fakeUC{service: domain.Service{ID: "s1", CustomerID: "u1", State: "active"}}
	h := handler.NewRestHandler(uc).Handler()

	resp, body := get(t, h, handler.BasePath+"/s1?relatedParty.id=u1")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, `"id":"s1"`)

	resp, body = get(t, h, handler.BasePath+"/s1?relatedParty.id=other")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.JSONEq(t, `{"code":"notFound","reason":"service not found"}`, body)

	uc.service.CustomerID = ""
	resp, _ = get(t, h, handler.BasePath+"/s1?relatedParty.id=u1")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)

	resp, _ = get(t, h, handler.BasePath+"/s1?relatedParty.id=")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestRest_GetServiceScopeKeepsAnUnderlyingError(t *testing.T) {
	h := handler.NewRestHandler(&fakeUC{err: errors.New("db")}).Handler()
	resp, _ := get(t, h, handler.BasePath+"/s1?relatedParty.id=u1")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

func TestRest_ListServicesRefusesAnEmptyCustomerFilter(t *testing.T) {
	uc := &fakeUC{list: []domain.Service{{ID: "a", CustomerID: "other"}}}
	resp, body := get(t, handler.NewRestHandler(uc).Handler(), handler.BasePath+"?relatedParty.id=")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.NotContains(t, body, `"id":"a"`)
}

func TestRest_ListServicesRefusesAnUnknownOrEmptyState(t *testing.T) {
	uc := &fakeUC{list: []domain.Service{{ID: "a"}}}
	h := handler.NewRestHandler(uc).Handler()
	for _, q := range []string{"state=", "state=Active", "state=completed"} {
		resp, body := get(t, h, handler.BasePath+"?"+q)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, q)
		assert.NotContains(t, body, `"id":"a"`, q)
	}
}

func TestRest_ListServicesRejectsBadPaging(t *testing.T) {
	h := handler.NewRestHandler(&fakeUC{}).Handler()
	for _, q := range []string{"offset=-1", "offset=x", "limit=0", "limit=501", "limit=x"} {
		resp, _ := get(t, h, handler.BasePath+"?"+q)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, q)
	}
	resp, _ := get(t, h, handler.BasePath+"?limit=500")
	assert.Equal(t, http.StatusOK, resp.StatusCode, "500 is the largest page")
}

func TestRest_ListServicesFailure(t *testing.T) {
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

func TestHandleStateChanged_ADeleteItemCarriesTheItemItTerminates(t *testing.T) {
	uc := &fakeUC{}
	payload := `{"serviceOrder":{"id":"so2","orderId":"term-1","customerId":"cust-1","state":"completed","serviceOrderItem":[
		{"id":"1.1","action":"delete","service":{"serviceSpecification":{"id":"CFS_HSI"}},"terminates":{"orderId":"po1","itemId":"1.1"}}]}}`

	require.NoError(t, handler.NewEventHandler(uc).HandleServiceOrderStateChanged(context.Background(), []byte(payload)))

	require.Len(t, uc.events, 1)
	assert.Equal(t, []domain.ServiceOrderItem{
		{ID: "1.1", Action: "delete", SpecificationID: "CFS_HSI", Terminates: &domain.Target{ProductOrderID: "po1", ServiceOrderItemID: "1.1"}},
	}, uc.events[0].Items)
}
