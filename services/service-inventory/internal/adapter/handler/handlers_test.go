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
	erased  []string
}

func (f *fakeUC) EraseCustomer(_ context.Context, id string) error {
	f.erased = append(f.erased, id)
	return f.err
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
	return getAs(t, h, operatorToken(), path)
}

// getAs sends a GET with the bearer token tok (none when empty).
func getAs(t *testing.T, h http.Handler, tok, path string) (*http.Response, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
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

	resp, body := get(t, serve(uc), handler.BasePath+"/s1")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	assert.JSONEq(t, `{"id":"s1","href":"`+handler.BasePath+`/s1","state":"active","startDate":"2026-12-01T10:00:00Z",
		"serviceSpecification":{"id":"CFS_HSI"},"relatedParty":[{"id":"u1","role":"customer"}],
		"serviceOrderItem":[{"serviceOrderId":"so1","itemId":"1","itemAction":"add"}],"@type":"Service"}`, body)
}

func TestRest_GetServiceWithoutCustomerOrSpecification(t *testing.T) {
	uc := &fakeUC{service: domain.Service{ID: "s1", State: "active"}}

	_, body := get(t, serve(uc), handler.BasePath+"/s1")

	assert.NotContains(t, body, "relatedParty")
	assert.NotContains(t, body, "serviceSpecification")
}

func TestRest_GetServiceFailures(t *testing.T) {
	h := func(err error) http.Handler { return serve(&fakeUC{err: err}) }

	resp, body := get(t, h(domain.ErrNotFound), handler.BasePath+"/s1")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.JSONEq(t, `{"code":"notFound","reason":"service not found"}`, body)

	resp, body = get(t, h(errors.New("db password leaked")), handler.BasePath+"/s1")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.NotContains(t, body, "leaked")
}

func TestRest_ListServicesPagesFiltersAndCounts(t *testing.T) {
	uc := &fakeUC{list: []domain.Service{{ID: "a"}, {ID: "b"}}, total: 7}
	h := serve(uc)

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

func TestRest_GetServiceKeepsAnUnderlyingError(t *testing.T) {
	resp, _ := get(t, serve(&fakeUC{err: errors.New("db")}), handler.BasePath+"/s1")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

func TestRest_ListServicesRefusesAnEmptyCustomerFilter(t *testing.T) {
	uc := &fakeUC{list: []domain.Service{{ID: "a", CustomerID: "other"}}}
	resp, body := get(t, serve(uc), handler.BasePath+"?relatedParty.id=")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.NotContains(t, body, `"id":"a"`)
}

func TestRest_ListServicesRefusesAnUnknownOrEmptyState(t *testing.T) {
	uc := &fakeUC{list: []domain.Service{{ID: "a"}}}
	h := serve(uc)
	for _, q := range []string{"state=", "state=Active", "state=completed"} {
		resp, body := get(t, h, handler.BasePath+"?"+q)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, q)
		assert.NotContains(t, body, `"id":"a"`, q)
	}
}

func TestRest_ListServicesRejectsBadPaging(t *testing.T) {
	h := serve(&fakeUC{})
	for _, q := range []string{"offset=-1", "offset=x", "limit=0", "limit=501", "limit=x"} {
		resp, _ := get(t, h, handler.BasePath+"?"+q)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, q)
	}
	resp, _ := get(t, h, handler.BasePath+"?limit=500")
	assert.Equal(t, http.StatusOK, resp.StatusCode, "500 is the largest page")
}

func TestRest_ListServicesFailure(t *testing.T) {
	resp, _ := get(t, serve(&fakeUC{listErr: errors.New("x")}), handler.BasePath)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

func TestRest_UnknownPathIsAJSON404(t *testing.T) {
	resp, body := get(t, serve(&fakeUC{}), "/nope")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.JSONEq(t, `{"code":"notFound","reason":"no such resource"}`, body)
}

func TestRest_UnroutedVerbsOnTheKnownPathsAre405WithAllowGET(t *testing.T) {
	h := serve(&fakeUC{})
	for _, path := range []string{handler.BasePath, handler.BasePath + "/s1"} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			req := httptest.NewRequest(method, path, nil)
			req.Header.Set("Authorization", "Bearer "+operatorToken())
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			assert.Equal(t, http.StatusMethodNotAllowed, rec.Code, method+" "+path)
			assert.Equal(t, "GET", rec.Header().Get("Allow"), method+" "+path)
			assert.JSONEq(t, `{"code":"methodNotAllowed","reason":"method not allowed: use GET"}`, rec.Body.String())
		}
	}
}

func TestRest_UnroutedVerbWithoutATokenIs401(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, handler.BasePath, nil)
	rec := httptest.NewRecorder()
	serve(&fakeUC{}).ServeHTTP(rec, req)
	assert.Equal(t, http.StatusUnauthorized, rec.Code)
}

type failingWriter struct{ header http.Header }

func (w *failingWriter) Header() http.Header       { return w.header }
func (w *failingWriter) WriteHeader(int)           {}
func (w *failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestRest_ABrokenConnectionIsLoggedNotFatal(t *testing.T) {
	h := serve(&fakeUC{})
	req := httptest.NewRequest(http.MethodGet, handler.BasePath, nil)
	req.Header.Set("Authorization", "Bearer "+operatorToken())
	assert.NotPanics(t, func() { h.ServeHTTP(&failingWriter{header: http.Header{}}, req) })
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
