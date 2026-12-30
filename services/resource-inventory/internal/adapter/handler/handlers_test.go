package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/resource-inventory/internal/adapter/handler"
	"tmf/services/resource-inventory/internal/core/domain"
)

type fakeUC struct {
	completed []domain.ResourceOrderEvent
	cancelled []domain.ResourceOrderEvent
	activated []domain.ServiceActivationEvent
	err       error
	resource  domain.Resource
	list      []domain.Resource
	filter    domain.Filter
	offset    int
	limit     int
	total     int
	gotID     string
}

func (f *fakeUC) ResourceOrderCompleted(_ context.Context, e domain.ResourceOrderEvent) error {
	f.completed = append(f.completed, e)
	return f.err
}

func (f *fakeUC) ResourceOrderCancelled(_ context.Context, e domain.ResourceOrderEvent) error {
	f.cancelled = append(f.cancelled, e)
	return f.err
}

func (f *fakeUC) ServiceActivationCompleted(_ context.Context, e domain.ServiceActivationEvent) error {
	f.activated = append(f.activated, e)
	return f.err
}

func (f *fakeUC) GetResource(_ context.Context, id string) (domain.Resource, error) {
	f.gotID = id
	return f.resource, f.err
}

func (f *fakeUC) ListResources(_ context.Context, flt domain.Filter, offset, limit int) ([]domain.Resource, int, error) {
	f.filter, f.offset, f.limit = flt, offset, limit
	return f.list, f.total, f.err
}

const orderEvent = `{"resourceOrder":{"id":"ro1","externalId":"so1:1","state":"completed","completionDate":"2026-12-01T10:00:00Z","orderItem":[
	{"id":"1","action":"add","state":"completed","resource":{"id":"p1","name":"OLT-01/1/1","resourceSpecification":{"id":"RS_PORT"}}},
	{"id":"2","action":"add","state":"completed","resource":{"id":"p2","name":"ONT-0001","resourceSpecification":{"id":"RS_ONT"}}}]}}`

var wantEvent = domain.ResourceOrderEvent{
	ResourceOrderID: "ro1", ExternalID: "so1:1",
	Items: []domain.OrderItem{
		{ID: "1", Action: "add", ResourceID: "p1", ResourceName: "OLT-01/1/1", SpecificationID: "RS_PORT"},
		{ID: "2", Action: "add", ResourceID: "p2", ResourceName: "ONT-0001", SpecificationID: "RS_ONT"},
	},
}

func TestHandleCompleted_PassesTheEventToTheUseCase(t *testing.T) {
	uc := &fakeUC{}

	require.NoError(t, handler.NewEventHandler(uc).HandleResourceOrderCompleted(context.Background(), []byte(orderEvent)))

	assert.Equal(t, []domain.ResourceOrderEvent{wantEvent}, uc.completed)
	assert.Empty(t, uc.cancelled)
}

func TestHandleCancelled_PassesTheEventToTheUseCase(t *testing.T) {
	uc := &fakeUC{}

	require.NoError(t, handler.NewEventHandler(uc).HandleResourceOrderCancelled(context.Background(), []byte(orderEvent)))

	assert.Equal(t, []domain.ResourceOrderEvent{wantEvent}, uc.cancelled)
	assert.Empty(t, uc.completed)
}

const activationEvent = `{"serviceActivation":{"id":"a1","externalId":"so1:1","serviceOrderId":"so1","itemId":"1","state":"completed","serviceTest":{"result":"passed"}}}`

func TestHandleServiceActivationCompleted_PassesTheEventToTheUseCase(t *testing.T) {
	uc := &fakeUC{}

	require.NoError(t, handler.NewEventHandler(uc).HandleServiceActivationCompleted(context.Background(), []byte(activationEvent)))

	assert.Equal(t, []domain.ServiceActivationEvent{{ExternalID: "so1:1", State: "completed"}}, uc.activated)
	assert.Empty(t, uc.completed)
}

func TestHandleServiceActivationCompleted_ErrorClassification(t *testing.T) {
	boom := errors.New("db down")
	for name, tc := range map[string]struct {
		payload   string
		err       error
		permanent bool
	}{
		"not JSON":          {"{", nil, true},
		"invalid event":     {activationEvent, domain.ErrInvalidEvent, true},
		"transient failure": {activationEvent, boom, false},
	} {
		t.Run(name, func(t *testing.T) {
			err := handler.NewEventHandler(&fakeUC{err: tc.err}).HandleServiceActivationCompleted(context.Background(), []byte(tc.payload))
			require.Error(t, err)
			assert.Equal(t, tc.permanent, rabbitmq.IsPermanent(err))
		})
	}
}

func TestHandle_ErrorClassification(t *testing.T) {
	boom := errors.New("db down")
	cases := []struct {
		name      string
		payload   string
		err       error
		permanent bool
	}{
		{"not JSON", "{", nil, true},
		{"invalid event", orderEvent, domain.ErrInvalidEvent, true},
		{"transient failure", orderEvent, boom, false},
		{"success", orderEvent, nil, false},
	}
	h := func(uc *fakeUC) map[string]func(context.Context, []byte) error {
		e := handler.NewEventHandler(uc)
		return map[string]func(context.Context, []byte) error{"completed": e.HandleResourceOrderCompleted, "cancelled": e.HandleResourceOrderCancelled}
	}
	for _, tc := range cases {
		for kind, fn := range h(&fakeUC{err: tc.err}) {
			t.Run(tc.name+" "+kind, func(t *testing.T) {
				err := fn(context.Background(), []byte(tc.payload))
				switch {
				case tc.name == "success":
					assert.NoError(t, err)
				case tc.permanent:
					require.Error(t, err)
					assert.True(t, rabbitmq.IsPermanent(err), "must be dead-lettered, not retried")
				default:
					assert.ErrorIs(t, err, boom)
					assert.False(t, rabbitmq.IsPermanent(err), "a transient failure is retried")
				}
			})
		}
	}
}

// do sends GET target with the operator's token: the one the API's behaviour tests read with.
func do(h http.Handler, target string) *httptest.ResponseRecorder {
	return doAs(h, operatorToken(), target)
}

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func sample(id, state string) domain.Resource {
	r := domain.Resource{
		ID: id, ResourceOrderID: "ro1", ResourceOrderItemID: "1", ExternalID: "so1:1", PoolResourceID: "p1",
		Name: "OLT-01/1/1", SpecificationID: "RS_PORT", State: state, CreatedAt: t0,
	}
	if state == domain.StateRetired {
		end := t0.Add(time.Hour)
		r.RetiredAt = &end
	}
	return r
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out
}

func TestGet_TMF639Representation(t *testing.T) {
	uc := &fakeUC{resource: sample("r1", domain.StateReserved)}

	rec := do(serve(uc), handler.BasePath+"/r1")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	assert.Equal(t, "r1", uc.gotID)
	assert.JSONEq(t, `{
		"id":"r1","href":"/tmf-api/resourceInventoryManagement/v4/resource/r1","name":"OLT-01/1/1",
		"lifecycleState":"reserved","resourceStatus":"reserved","usageState":"idle",
		"startOperatingDate":"2026-12-01T10:00:00Z",
		"resourceSpecification":{"id":"RS_PORT"},
		"resourceCharacteristic":[{"name":"poolResourceId","value":"p1"}],
		"resourceOrder":{"id":"ro1","itemId":"1","externalId":"so1:1"},
		"@type":"Resource"}`, rec.Body.String())
}

func TestGet_RetiredHasAnEndDateAndNoSpecificationWhenUnknown(t *testing.T) {
	r := sample("r1", domain.StateRetired)
	r.SpecificationID, r.ExternalID = "", ""
	uc := &fakeUC{resource: r}

	body := decode[map[string]any](t, do(serve(uc), handler.BasePath+"/r1"))

	assert.Equal(t, "retired", body["lifecycleState"])
	assert.Equal(t, "suspended", body["resourceStatus"])
	assert.Equal(t, "2026-12-01T11:00:00Z", body["endOperatingDate"])
	assert.NotContains(t, body, "resourceSpecification")
	assert.Equal(t, map[string]any{"id": "ro1", "itemId": "1"}, body["resourceOrder"])
}

func TestGet_Failures(t *testing.T) {
	rec := do(serve(&fakeUC{err: domain.ErrNotFound}), handler.BasePath+"/x")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.JSONEq(t, `{"code":"notFound","reason":"resource not found"}`, rec.Body.String())

	rec = do(serve(&fakeUC{err: errors.New("db down")}), handler.BasePath+"/x")
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.JSONEq(t, `{"code":"internalError","reason":"internal error"}`, rec.Body.String())
}

func TestList_FiltersPagingAndHeaders(t *testing.T) {
	uc := &fakeUC{list: []domain.Resource{sample("a", domain.StateReserved), sample("b", domain.StateRetired)}, total: 9}

	rec := do(serve(uc), handler.BasePath+"?lifecycleState=reserved&resourceSpecification.id=RS_PORT&name=OLT-01/1/1&externalId=so1:1&offset=2&limit=5")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, domain.Filter{State: "reserved", SpecificationID: "RS_PORT", Name: "OLT-01/1/1", ExternalID: "so1:1"}, uc.filter)
	assert.Equal(t, 2, uc.offset)
	assert.Equal(t, 5, uc.limit)
	assert.Equal(t, "9", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, "2", rec.Header().Get("X-Result-Count"))
	out := decode[[]map[string]any](t, rec)
	require.Len(t, out, 2)
	assert.Equal(t, "a", out[0]["id"])
}

func TestList_DefaultsAndEmptyListIsAnArray(t *testing.T) {
	uc := &fakeUC{}

	rec := do(serve(uc), handler.BasePath)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, domain.Filter{}, uc.filter)
	assert.Equal(t, 0, uc.offset)
	assert.Equal(t, 100, uc.limit)
	assert.JSONEq(t, `[]`, rec.Body.String())
	assert.Equal(t, "0", rec.Header().Get("X-Total-Count"))
}

func TestList_Rejects(t *testing.T) {
	for name, target := range map[string]string{
		"negative offset":       "?offset=-1",
		"offset not a number":   "?offset=x",
		"limit zero":            "?limit=0",
		"limit over the max":    "?limit=501",
		"limit not a number":    "?limit=x",
		"unknown state":         "?lifecycleState=active",
		"empty state":           "?lifecycleState=",
		"empty specification":   "?resourceSpecification.id=",
		"empty name":            "?name=",
		"empty externalId":      "?externalId=",
		"state on a second key": "?name=n&lifecycleState=Reserved",
	} {
		t.Run(name, func(t *testing.T) {
			uc := &fakeUC{}
			rec := do(serve(uc), handler.BasePath+target)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), `"code":"badRequest"`)
			assert.Empty(t, uc.limit, "the use case is not reached")
		})
	}
}

func TestList_AcceptsTheMaximumLimitAndEveryState(t *testing.T) {
	for _, s := range []string{"reserved", "installed", "inService", "retired"} {
		uc := &fakeUC{}
		rec := do(serve(uc), handler.BasePath+"?limit=500&lifecycleState="+s)
		assert.Equal(t, http.StatusOK, rec.Code, s)
		assert.Equal(t, 500, uc.limit)
		assert.Equal(t, s, uc.filter.State)
	}
}

func TestList_Failure(t *testing.T) {
	rec := do(serve(&fakeUC{err: errors.New("db down")}), handler.BasePath)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestUnknownRouteIsAJSON404(t *testing.T) {
	rec := do(serve(&fakeUC{}), "/tmf-api/resourceInventoryManagement/v4/other")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.JSONEq(t, `{"code":"notFound","reason":"no such resource"}`, rec.Body.String())

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, handler.BasePath, nil)
	req.Header.Set("Authorization", "Bearer "+operatorToken())
	serve(&fakeUC{}).ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code, "the API is read only")
}

// failingWriter makes the response encoder fail after the headers.
type failingWriter struct{ header http.Header }

func (w *failingWriter) Header() http.Header       { return w.header }
func (w *failingWriter) WriteHeader(int)           {}
func (w *failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestEncodeFailureIsLoggedNotPanicked(t *testing.T) {
	w := &failingWriter{header: http.Header{}}
	assert.NotPanics(t, func() {
		req := httptest.NewRequest(http.MethodGet, handler.BasePath+"/r1", nil)
		req.Header.Set("Authorization", "Bearer "+operatorToken())
		serve(&fakeUC{resource: sample("r1", domain.StateReserved)}).ServeHTTP(w, req)
	})
}
