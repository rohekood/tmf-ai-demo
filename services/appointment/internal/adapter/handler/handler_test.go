package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth"
	"tmf/pkg/audituser"
	"tmf/services/appointment/internal/adapter/handler"
	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
)

const (
	searchPath = "/tmf-api/appointment/v4/searchTimeSlot"
	apptPath   = "/tmf-api/appointment/v4/appointment"
	woPath     = "/tmf-api/workOrderManagement/v4/workOrder"
)

var (
	tue10 = time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	done  = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
)

// fakeService records what the handler passes in and answers with the configured result.
type fakeService struct {
	slots []ports.AvailableSlot
	appt  *domain.Appointment
	appts []*domain.Appointment
	wo    *domain.WorkOrder
	wos   []*domain.WorkOrder
	total int
	err   error

	gotSearch  ports.SearchRequest
	gotBooking ports.BookingRequest
	gotID      string
	gotState   string
	// gotAssigned is the technician AssignTechnician was asked for.
	gotAssigned string
	gotAppts    ports.AppointmentFilter
	gotWos      ports.WorkOrderFilter
	gotUser     string
	gotResched  ports.RescheduleRequest
	cancelled   bool

	techs   []domain.Technician
	tech    *domain.Technician
	gotTech domain.Technician
}

func (f *fakeService) SearchTimeSlots(_ context.Context, r ports.SearchRequest) ([]ports.AvailableSlot, error) {
	f.gotSearch = r
	return f.slots, f.err
}

func (f *fakeService) Book(ctx context.Context, r ports.BookingRequest) (*domain.Appointment, *domain.WorkOrder, error) {
	f.gotBooking, f.gotUser = r, audituser.FromContext(ctx, "none")
	return f.appt, f.wo, f.err
}

func (f *fakeService) GetAppointment(_ context.Context, id string) (*domain.Appointment, error) {
	f.gotID = id
	return f.appt, f.err
}

func (f *fakeService) ListAppointments(_ context.Context, fl ports.AppointmentFilter) ([]*domain.Appointment, int, error) {
	f.gotAppts = fl
	return f.appts, f.total, f.err
}

func (f *fakeService) GetWorkOrder(_ context.Context, id string) (*domain.WorkOrder, error) {
	f.gotID = id
	return f.wo, f.err
}

func (f *fakeService) ListWorkOrders(_ context.Context, fl ports.WorkOrderFilter) ([]*domain.WorkOrder, int, error) {
	f.gotWos = fl
	return f.wos, f.total, f.err
}

func (f *fakeService) ChangeWorkOrderState(_ context.Context, id, state string) (*domain.WorkOrder, error) {
	f.gotID, f.gotState = id, state
	return f.wo, f.err
}

func (f *fakeService) AssignTechnician(_ context.Context, id, technicianID string) (*domain.WorkOrder, error) {
	f.gotID, f.gotAssigned = id, technicianID
	return f.wo, f.err
}

func (f *fakeService) Cancel(_ context.Context, id string) (*domain.Appointment, error) {
	f.gotID, f.cancelled = id, true
	return f.appt, f.err
}

func (f *fakeService) Reschedule(_ context.Context, id string, r ports.RescheduleRequest) (*domain.Appointment, error) {
	f.gotID, f.gotResched = id, r
	return f.appt, f.err
}

func sampleAppt() *domain.Appointment {
	return &domain.Appointment{
		ID: "11111111-1111-4111-8111-111111111111", TechnicianID: "TECH-001", Start: tue10, End: tue10.Add(2 * time.Hour), Status: domain.AppointmentConfirmed,
		CustomerID: "cust-1", OrderID: "ord-1", PlaceID: "place-1", WorkOrderID: "22222222-2222-4222-8222-222222222222", CreatedAt: tue10, UpdatedAt: tue10,
	}
}

func sampleWO() *domain.WorkOrder {
	return &domain.WorkOrder{
		ID: "22222222-2222-4222-8222-222222222222", AppointmentID: "11111111-1111-4111-8111-111111111111", TechnicianID: "TECH-001", WorkType: domain.WorkTypeInstallation,
		State: domain.WorkAcknowledged, ScheduledStart: tue10, ScheduledEnd: tue10.Add(2 * time.Hour), OrderID: "ord-1",
		CreatedAt: tue10, UpdatedAt: tue10,
	}
}

// stubAuth accepts the tokens of tokenPrincipals and refuses every other.
var stubAuth = stubAuthenticator(tokenPrincipals)

type stubAuthenticator map[string]apiauth.Principal

func (s stubAuthenticator) Authenticate(_ context.Context, token string) (apiauth.Principal, error) {
	if p, ok := s[token]; ok {
		return p, nil
	}
	return apiauth.Principal{}, errors.New("invalid token")
}

// The tokens the tests present. "operator" has every scope (the first tests of each route run as
// it); the others are the callers the auth tests tell apart.
var tokenPrincipals = map[string]apiauth.Principal{
	"operator": {Subject: "operator-sub", Scopes: []string{
		handler.ScopeReadAny, handler.ScopeCreateAny, handler.ScopeUpdateAny,
		handler.ScopeWorkOrderReadAny, handler.ScopeWorkOrderUpdateAny, handler.ScopeTechnicianManageAny}},
	"customer":      {Subject: "auth0|cust-1", CustomerID: "cust-1", Scopes: []string{handler.ScopeRead, handler.ScopeUpdate}},
	"customer-read": {Subject: "auth0|cust-1", CustomerID: "cust-1", Scopes: []string{handler.ScopeRead}},
	// The customer id claim in another form than the one stored (the canonical, lower case, one).
	"customer-upper": {Subject: "auth0|up", CustomerID: " 0A1B2C3D-0000-4000-8000-ABCDEF012345 ", Scopes: []string{handler.ScopeRead, handler.ScopeUpdate}},
	"customer-2":     {Subject: "auth0|cust-2", CustomerID: "cust-2", Scopes: []string{handler.ScopeRead, handler.ScopeUpdate}},
	// A customer scope on a token that carries no customer owns nothing.
	"no-customer": {Subject: "auth0|x", Scopes: []string{handler.ScopeRead, handler.ScopeUpdate}},
	"field":       {Subject: "field-app", Scopes: []string{handler.ScopeWorkOrderReadAny, handler.ScopeWorkOrderUpdateAny}},
	"booking-svc": {Subject: "bff", Scopes: []string{handler.ScopeCreateAny, handler.ScopeReadAny}},
	"no-scope":    {Subject: "nobody"},
	// A viewer of work orders: reads them, never moves one.
	"wo-reader": {Subject: "viewer", Scopes: []string{handler.ScopeWorkOrderReadAny, handler.ScopeReadAny}},
	// A token whose scope list holds an empty entry must not satisfy an operation that has no customer scope.
	"empty-scope": {Subject: "odd", CustomerID: "cust-1", Scopes: []string{""}},
}

// serve calls the API as the operator unless hdr sets its own Authorization header.
func serve(t *testing.T, svc ports.Scheduling, method, target, body string, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	return serveAs(t, svc, "operator", method, target, body, hdr...)
}

// serveAs calls the API with the bearer token ("" sends none) of one of tokenPrincipals.
func serveAs(t *testing.T, svc ports.Scheduling, token, method, target, body string, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	handler.New(svc, stubAuth).Register(mux)
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	handler.Middleware(mux, slog.New(slog.NewTextHandler(io.Discard, nil))).ServeHTTP(rec, req)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	return out
}

func assertError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	assert.Equal(t, status, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	out := decode(t, rec)
	assert.Equal(t, code, out["code"])
	assert.NotEmpty(t, out["message"])
	assert.Equal(t, http.StatusText(status), out["reason"])
	assert.Equal(t, strconv.Itoa(status), out["status"])
}

func TestSearch_ReturnsTheAvailableSlots(t *testing.T) {
	svc := &fakeService{slots: []ports.AvailableSlot{{Slot: domain.Slot{Start: tue10, End: tue10.Add(2 * time.Hour)}, Free: 2}}}
	body := `{"requestedTimeSlot":[{"validFor":{"startDateTime":"2026-12-29T08:00:00Z","endDateTime":"2026-12-30T08:00:00Z"}}],
	  "relatedPlace":{"id":"place-1"}}`

	rec := serve(t, svc, http.MethodPost, searchPath, body)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC), svc.gotSearch.From)
	assert.Equal(t, time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC), svc.gotSearch.To)
	out := decode(t, rec)
	assert.Equal(t, "done", out["status"])
	assert.Equal(t, "SearchTimeSlot", out["@type"])
	assert.Len(t, out["id"], 36)
	_, err := time.Parse(time.RFC3339, out["searchDate"].(string))
	assert.NoError(t, err)
	assert.Equal(t, map[string]any{"id": "place-1"}, out["relatedPlace"])
	assert.Len(t, out["requestedTimeSlot"], 1)
	assert.Equal(t, []any{map[string]any{"validFor": map[string]any{
		"startDateTime": "2026-12-29T10:00:00Z", "endDateTime": "2026-12-29T12:00:00Z"}}}, out["availableTimeSlot"])
}

func TestSearch_AnEmptyBodyOrNoRangeSearchesTheDefaultRange(t *testing.T) {
	svc := &fakeService{}
	rec := serve(t, svc, http.MethodPost, searchPath, `{}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.True(t, svc.gotSearch.From.IsZero() && svc.gotSearch.To.IsZero())
	out := decode(t, rec)
	assert.Equal(t, []any{}, out["availableTimeSlot"], "arrays, never null")
	assert.Equal(t, []any{}, out["requestedTimeSlot"])

	rec = serve(t, svc, http.MethodPost, searchPath, `{"requestedTimeSlot":[{"validFor":{}}]}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.True(t, svc.gotSearch.From.IsZero())
}

func TestSearch_Failures(t *testing.T) {
	assertError(t, serve(t, &fakeService{}, http.MethodPost, searchPath, `{`), 400, "badRequest")
	assertError(t, serve(t, &fakeService{}, http.MethodPost, searchPath,
		`{"requestedTimeSlot":[{"validFor":{"startDateTime":"tomorrow"}}]}`), 400, "badRequest")
	assertError(t, serve(t, &fakeService{}, http.MethodPost, searchPath,
		`{"requestedTimeSlot":[{"validFor":{"endDateTime":"tomorrow"}}]}`), 400, "badRequest")
	assertError(t, serve(t, &fakeService{err: domain.Invalid("the end must be after the start")}, http.MethodPost, searchPath, `{}`), 400, "invalidBody")
}

func TestBook_Returns201WithTheAppointmentAndItsWorkOrder(t *testing.T) {
	svc := &fakeService{appt: sampleAppt(), wo: sampleWO()}
	body := `{"validFor":{"startDateTime":"2026-12-29T10:00:00Z","endDateTime":"2026-12-29T12:00:00Z"},
	  "relatedParty":[{"id":"cust-1","role":"customer"},{"id":"TECH-001","role":"technician"},{"id":"x","role":"other"}],
	  "relatedEntity":[{"id":"ord-1","role":"productOrder"},{"id":"y","role":"other"}],
	  "relatedPlace":{"id":"place-1"},"status":"ignored"}`

	rec := serve(t, svc, http.MethodPost, apptPath, body, "X-User-ID", "alice")

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour), TechnicianID: "TECH-001",
		CustomerID: "cust-1", OrderID: "ord-1", PlaceID: "place-1"}, svc.gotBooking)
	assert.Equal(t, "operator-sub", svc.gotUser, "the audit user is the token's subject, not the X-User-ID header")
	assert.Equal(t, apptPath+"/11111111-1111-4111-8111-111111111111", rec.Header().Get("Location"))
	assert.JSONEq(t, `{"id":"11111111-1111-4111-8111-111111111111","href":"`+apptPath+`/11111111-1111-4111-8111-111111111111","status":"confirmed","creationDate":"2026-12-29T10:00:00Z",
		"lastUpdate":"2026-12-29T10:00:00Z","validFor":{"startDateTime":"2026-12-29T10:00:00Z","endDateTime":"2026-12-29T12:00:00Z"},
		"relatedParty":[{"id":"TECH-001","role":"technician"},{"id":"cust-1","role":"customer"}],
		"relatedEntity":[{"id":"ord-1","role":"productOrder"},
		  {"id":"22222222-2222-4222-8222-222222222222","href":"`+woPath+`/22222222-2222-4222-8222-222222222222","role":"workOrder","@referredType":"WorkOrder"}],
		"relatedPlace":{"id":"place-1"},"@type":"Appointment"}`, rec.Body.String())
}

func TestBook_MinimalAppointmentOmitsTheUnsetReferences(t *testing.T) {
	a := sampleAppt()
	a.CustomerID, a.OrderID, a.PlaceID, a.WorkOrderID = "", "", "", ""
	rec := serve(t, &fakeService{appt: a}, http.MethodPost, apptPath,
		`{"validFor":{"startDateTime":"2026-12-29T10:00:00Z","endDateTime":"2026-12-29T12:00:00Z"}}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	out := decode(t, rec)
	assert.Len(t, out["relatedParty"], 1)
	assert.NotContains(t, out, "relatedEntity")
	assert.NotContains(t, out, "relatedPlace")
}

func TestBook_Failures(t *testing.T) {
	assertError(t, serve(t, &fakeService{}, http.MethodPost, apptPath, `[`), 400, "badRequest")
	assertError(t, serve(t, &fakeService{}, http.MethodPost, apptPath, `{}`), 400, "badRequest")
	assertError(t, serve(t, &fakeService{}, http.MethodPost, apptPath,
		`{"validFor":{"startDateTime":"2026-12-29T10:00:00Z","endDateTime":"x"}}`), 400, "badRequest")
	valid := `{"validFor":{"startDateTime":"2026-12-29T10:00:00Z","endDateTime":"2026-12-29T12:00:00Z"}}`
	rec := serve(t, &fakeService{err: domain.ErrSlotUnavailable}, http.MethodPost, apptPath, valid)
	assertError(t, rec, 409, "conflict")
	assert.Contains(t, decode(t, rec)["message"], "no longer available")
	assertError(t, serve(t, &fakeService{err: domain.Invalid("not a slot")}, http.MethodPost, apptPath, valid), 400, "invalidBody")
}

func TestErrors_MapToTheTMFErrorEnvelope(t *testing.T) {
	boom := errors.New("connection to db at 10.0.0.1 refused")
	rec := serve(t, &fakeService{err: boom}, http.MethodGet, apptPath+"/11111111-1111-4111-8111-111111111111", "")
	assertError(t, rec, 500, "internalError")
	assert.NotContains(t, rec.Body.String(), "10.0.0.1", "the cause is logged, never sent")
	assertError(t, serve(t, &fakeService{err: domain.ErrNotFound}, http.MethodGet, apptPath+"/11111111-1111-4111-8111-111111111111", ""), 404, "notFound")
	assertError(t, serve(t, &fakeService{err: domain.ErrInvalidTransition}, http.MethodGet, woPath+"/22222222-2222-4222-8222-222222222222", ""), 409, "conflict")
}

func TestGetAndListAppointments(t *testing.T) {
	svc := &fakeService{appt: sampleAppt(), appts: []*domain.Appointment{sampleAppt()}, total: 5}

	rec := serve(t, svc, http.MethodGet, apptPath+"/11111111-1111-4111-8111-111111111111", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "11111111-1111-4111-8111-111111111111", svc.gotID)
	assert.Equal(t, "11111111-1111-4111-8111-111111111111", decode(t, rec)["id"])

	rec = serve(t, svc, http.MethodGet, apptPath+"?relatedEntity.id=ord-1&status=confirmed&offset=2&limit=3", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, ports.AppointmentFilter{OrderID: "ord-1", Status: "confirmed", Offset: 2, Limit: 3}, svc.gotAppts)
	assert.Equal(t, "5", rec.Header().Get("X-Total-Count"))
	var list []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	assert.Len(t, list, 1)

	serve(t, svc, http.MethodGet, apptPath, "")
	assert.Equal(t, ports.AppointmentFilter{Limit: 100}, svc.gotAppts, "default page")

	assertError(t, serve(t, svc, http.MethodGet, apptPath+"?limit=0", ""), 400, "badRequest")
	assertError(t, serve(t, svc, http.MethodGet, apptPath+"?limit=501", ""), 400, "badRequest")
	assertError(t, serve(t, svc, http.MethodGet, apptPath+"?limit=x", ""), 400, "badRequest")
	assertError(t, serve(t, svc, http.MethodGet, apptPath+"?offset=-1", ""), 400, "badRequest")
	assertError(t, serve(t, svc, http.MethodGet, apptPath+"?offset=x", ""), 400, "badRequest")
	assertError(t, serve(t, &fakeService{err: domain.ErrNotFound}, http.MethodGet, apptPath, ""), 404, "notFound")
}

func TestGetAndListWorkOrders(t *testing.T) {
	completed := sampleWO()
	completed.State, completed.CompletedAt = domain.WorkCompleted, &done
	svc := &fakeService{wo: completed, wos: []*domain.WorkOrder{sampleWO()}, total: 1}

	rec := serve(t, svc, http.MethodGet, woPath+"/22222222-2222-4222-8222-222222222222", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"id":"22222222-2222-4222-8222-222222222222","href":"`+woPath+`/22222222-2222-4222-8222-222222222222","state":"completed","category":"installation",
		"requestedStartDate":"2026-12-29T10:00:00Z","requestedCompletionDate":"2026-12-29T12:00:00Z",
		"completionDate":"2026-12-29T12:00:00Z",
		"appointment":{"id":"11111111-1111-4111-8111-111111111111","href":"`+apptPath+`/11111111-1111-4111-8111-111111111111","@referredType":"Appointment"},
		"relatedParty":[{"id":"TECH-001","role":"technician"}],
		"relatedEntity":[{"id":"ord-1","role":"productOrder"}],"@type":"WorkOrder"}`, rec.Body.String())

	rec = serve(t, svc, http.MethodGet, woPath+"?state=acknowledged&appointment.id=11111111-1111-4111-8111-111111111111&relatedEntity.id=ord-1", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, ports.WorkOrderFilter{State: "acknowledged", AppointmentID: "11111111-1111-4111-8111-111111111111", OrderID: "ord-1", Limit: 100}, svc.gotWos)
	assert.Equal(t, "1", rec.Header().Get("X-Total-Count"))
	var list []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Len(t, list, 1)
	assert.NotContains(t, list[0], "completionDate")

	noOrder := sampleWO()
	noOrder.OrderID = ""
	rec = serve(t, &fakeService{wo: noOrder}, http.MethodGet, woPath+"/22222222-2222-4222-8222-222222222222", "")
	assert.NotContains(t, decode(t, rec), "relatedEntity")

	assertError(t, serve(t, svc, http.MethodGet, woPath+"?limit=0", ""), 400, "badRequest")
	assertError(t, serve(t, &fakeService{err: domain.ErrNotFound}, http.MethodGet, woPath, ""), 404, "notFound")
	assertError(t, serve(t, &fakeService{err: domain.ErrNotFound}, http.MethodGet, woPath+"/x", ""), 404, "notFound")
}

func TestPatchWorkOrder(t *testing.T) {
	completed := sampleWO()
	completed.State, completed.CompletedAt = domain.WorkCompleted, &done
	svc := &fakeService{wo: completed}

	for _, ct := range []string{"application/merge-patch+json", "application/json; charset=utf-8"} {
		rec := serve(t, svc, http.MethodPatch, woPath+"/22222222-2222-4222-8222-222222222222", `{"state":"completed"}`, "Content-Type", ct)
		require.Equal(t, http.StatusOK, rec.Code, ct)
		assert.Equal(t, "22222222-2222-4222-8222-222222222222", svc.gotID)
		assert.Equal(t, "completed", svc.gotState)
		assert.Equal(t, "completed", decode(t, rec)["state"])
	}

	assertError(t, serve(t, svc, http.MethodPatch, woPath+"/22222222-2222-4222-8222-222222222222", `{"state":"completed"}`, "Content-Type", "text/plain"), 415, "unsupportedMediaType")
	assertError(t, serve(t, svc, http.MethodPatch, woPath+"/22222222-2222-4222-8222-222222222222", `{"state":"completed"}`), 415, "unsupportedMediaType")
	assertError(t, serve(t, svc, http.MethodPatch, woPath+"/22222222-2222-4222-8222-222222222222", `{`, "Content-Type", "application/json"), 400, "badRequest")
	assertError(t, serve(t, &fakeService{err: domain.ErrInvalidTransition}, http.MethodPatch, woPath+"/22222222-2222-4222-8222-222222222222",
		`{"state":"inProgress"}`, "Content-Type", "application/json"), 409, "conflict")
}

func TestPatchWorkOrder_AssignsATechnician(t *testing.T) {
	const id = "22222222-2222-4222-8222-222222222222"
	moved := sampleWO()
	moved.TechnicianID = "TECH-002"
	svc := &fakeService{wo: moved}
	ct := []string{"Content-Type", "application/merge-patch+json"}

	rec := serve(t, svc, http.MethodPatch, woPath+"/"+id,
		`{"relatedParty":[{"id":"TECH-002","role":"technician"}]}`, ct...)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, id, svc.gotID)
	assert.Equal(t, "TECH-002", svc.gotAssigned)
	assert.Empty(t, svc.gotState, "the state path was not taken")
	assert.Contains(t, rec.Body.String(), `"id":"TECH-002","role":"technician"`)

	assertError(t, serve(t, svc, http.MethodPatch, woPath+"/"+id,
		`{"state":"inProgress","relatedParty":[{"id":"TECH-002","role":"technician"}]}`, ct...), 400, "invalidBody")
	assertError(t, serve(t, svc, http.MethodPatch, woPath+"/"+id, `{"relatedParty":[{"id":"CUST-1","role":"customer"}]}`, ct...), 400, "invalidBody")

	// Ambiguous input is refused, not resolved: nothing reaches the service.
	untouched := &fakeService{wo: moved}
	assertError(t, serve(t, untouched, http.MethodPatch, woPath+"/"+id,
		`{"relatedParty":[{"id":"TECH-001","role":"technician"},{"id":"TECH-002","role":"technician"}]}`, ct...), 400, "invalidBody")
	assertError(t, serve(t, untouched, http.MethodPatch, woPath+"/"+id,
		`{"relatedParty":[{"id":"CUST-1","role":"customer"},{"id":"TECH-002","role":"technician"}]}`, ct...), 400, "invalidBody")
	assertError(t, serve(t, untouched, http.MethodPatch, woPath+"/"+id,
		`{"relatedParty":[{"id":"TECH-002","role":"technician"},{"id":"CUST-1","role":"customer"}]}`, ct...), 400, "invalidBody")
	assertError(t, serve(t, untouched, http.MethodPatch, woPath+"/"+id, `{"relatedParty":[{"role":"technician"}]}`, ct...), 400, "invalidBody")
	for _, body := range []string{
		`{"relatedParty":[{"role":"technician"},{"id":"TECH-002","role":"technician"}]}`,
		`{"relatedParty":[{"id":"TECH-002","role":"technician"},{"role":"technician"}]}`,
		`{"relatedParty":[{"role":"technician"},{"role":"technician"}]}`,
		`{"relatedParty":[{"id":"TECH-002","role":"technician"},null]}`,
		`{"relatedParty":[null,{"id":"TECH-002","role":"technician"}]}`,
		`{"relatedParty":[null]}`,
		`{"relatedParty":[{"id":"TECH-002","role":"Technician"}]}`,
		`{"relatedParty":[{"id":"TECH-002","role":" technician"}]}`,
		`{"relatedParty":[{"id":"TECH-002"}]}`,
		`{"relatedParty":[]}`,
		`{"relatedParty":null}`,
		`{"relatedParty":[]  ,"state":""}`,
	} {
		assertError(t, serve(t, untouched, http.MethodPatch, woPath+"/"+id, body, ct...), 400, "invalidBody")
	}
	assert.Empty(t, untouched.gotID, "the service was not called")
	for status, err := range map[int]error{409: domain.ErrSlotUnavailable, 400: domain.Invalid("x"), 404: domain.ErrNotFound} {
		rec := serve(t, &fakeService{err: err}, http.MethodPatch, woPath+"/"+id, `{"relatedParty":[{"id":"TECH-002","role":"technician"}]}`, ct...)
		assert.Equal(t, status, rec.Code)
	}
	assertError(t, serve(t, &fakeService{err: domain.ErrInvalidTransition}, http.MethodPatch, woPath+"/"+id,
		`{"relatedParty":[{"id":"TECH-002","role":"technician"}]}`, ct...), 409, "conflict")
}

func TestPatchAppointment_Cancel(t *testing.T) {
	cancelled := sampleAppt()
	cancelled.Status = domain.AppointmentCancelled
	svc := &fakeService{appt: cancelled}
	rec := serve(t, svc, http.MethodPatch, apptPath+"/"+cancelled.ID, `{"status":"cancelled"}`, "Content-Type", "application/merge-patch+json")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, svc.cancelled)
	assert.Equal(t, cancelled.ID, svc.gotID)
	assert.Equal(t, "cancelled", decode(t, rec)["status"])
}

func TestPatchAppointment_Reschedule(t *testing.T) {
	svc := &fakeService{appt: sampleAppt()}
	body := `{"validFor":{"startDateTime":"2026-12-30T10:00:00Z","endDateTime":"2026-12-30T12:00:00Z"},"relatedParty":[{"id":"TECH-002","role":"technician"},{"id":"c","role":"customer"}]}`
	rec := serve(t, svc, http.MethodPatch, apptPath+"/"+svc.appt.ID, body, "Content-Type", "application/json")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.False(t, svc.cancelled)
	assert.Equal(t, ports.RescheduleRequest{
		Start: tue10.Add(24 * time.Hour), End: tue10.Add(26 * time.Hour), TechnicianID: "TECH-002",
	}, svc.gotResched)

	rec = serve(t, svc, http.MethodPatch, apptPath+"/"+svc.appt.ID,
		`{"validFor":{"startDateTime":"2026-12-30T10:00:00Z","endDateTime":"2026-12-30T12:00:00Z"}}`, "Content-Type", "application/json")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, svc.gotResched.TechnicianID)
}

func TestPatchAppointment_Refusals(t *testing.T) {
	id := sampleAppt().ID
	svc := &fakeService{appt: sampleAppt()}
	ct := []string{"Content-Type", "application/json"}
	assertError(t, serve(t, svc, http.MethodPatch, apptPath+"/"+id, `{"status":"cancelled"}`), 415, "unsupportedMediaType")
	assertError(t, serve(t, svc, http.MethodPatch, apptPath+"/abc", `{"status":"cancelled"}`, ct...), 404, "notFound")
	assertError(t, serve(t, svc, http.MethodPatch, apptPath+"/"+id, `{`, ct...), 400, "badRequest")
	assertError(t, serve(t, svc, http.MethodPatch, apptPath+"/"+id, `{"status":"completed"}`, ct...), 400, "invalidBody")
	assertError(t, serve(t, svc, http.MethodPatch, apptPath+"/"+id,
		`{"status":"cancelled","validFor":{"startDateTime":"2026-12-30T10:00:00Z","endDateTime":"2026-12-30T12:00:00Z"}}`, ct...), 400, "invalidBody")
	assertError(t, serve(t, svc, http.MethodPatch, apptPath+"/"+id, `{}`, ct...), 400, "invalidBody")
	assertError(t, serve(t, svc, http.MethodPatch, apptPath+"/"+id, `{"validFor":{"startDateTime":"x"}}`, ct...), 400, "badRequest")
	assert.False(t, svc.cancelled)
	assert.Empty(t, svc.gotID, "the service was never called")

	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrNotFound, 404, "notFound"}, {domain.ErrInvalidTransition, 409, "conflict"},
		{domain.ErrSlotUnavailable, 409, "conflict"}, {domain.Invalid("x"), 400, "invalidBody"},
		{domain.ErrOrderAlreadyBooked, 409, "orderAlreadyBooked"},
		{domain.ErrCustomerErased, 409, "customerErased"},
	} {
		failing := &fakeService{err: tc.err}
		assertError(t, serve(t, failing, http.MethodPatch, apptPath+"/"+id, `{"status":"cancelled"}`, ct...), tc.status, tc.code)
		assertError(t, serve(t, failing, http.MethodPatch, apptPath+"/"+id,
			`{"validFor":{"startDateTime":"2026-12-30T10:00:00Z","endDateTime":"2026-12-30T12:00:00Z"}}`, ct...), tc.status, tc.code)
	}
}

// The workforce system is external: its being down is a 503 the caller may retry, and editing a
// crew it owns is a 501; neither leaks the cause.
func TestWorkforceFailuresAreAnsweredAsUnavailableOrNotSupported(t *testing.T) {
	id := "22222222-2222-4222-8222-222222222222"
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{fmt.Errorf("dispatch: %w: dial tcp 10.0.0.1: refused", domain.ErrWorkforceUnavailable), 503, "workforceUnavailable"},
		{domain.ErrNotSupported, 501, "notSupported"},
	} {
		rec := serve(t, &fakeService{err: tc.err}, http.MethodPatch, woPath+"/"+id, `{"state":"inProgress"}`, "Content-Type", "application/merge-patch+json")
		assertError(t, rec, tc.status, tc.code)
		assert.NotContains(t, rec.Body.String(), "10.0.0.1")
	}
}

func TestDecodeBody_RejectsTrailingDataAndHugeBodies(t *testing.T) {
	assertError(t, serve(t, &fakeService{}, http.MethodPost, searchPath, `{} {}`), 400, "badRequest")
	huge := `{"x":"` + strings.Repeat("a", 1<<20) + `"}`
	assertError(t, serve(t, &fakeService{}, http.MethodPost, searchPath, huge), 413, "payloadTooLarge")
}

func TestUnknownPathAnswersTheJSONErrorEnvelope(t *testing.T) {
	assertError(t, serve(t, &fakeService{}, http.MethodGet, "/nope", ""), 404, "notFound")
}

func TestMiddleware_EchoesOrGeneratesTheCorrelationID(t *testing.T) {
	rec := serve(t, &fakeService{}, http.MethodGet, apptPath, "", "X-Correlation-ID", "corr-1")
	assert.Equal(t, "corr-1", rec.Header().Get("X-Correlation-ID"))
	rec = serve(t, &fakeService{}, http.MethodGet, apptPath, "")
	assert.Len(t, rec.Header().Get("X-Correlation-ID"), 36, "a generated UUID")
}

func TestAuditUserIsTheTokensSubjectForEveryCaller(t *testing.T) {
	svc := &fakeService{appt: sampleAppt()}
	body := `{"validFor":{"startDateTime":"2026-12-29T10:00:00Z","endDateTime":"2026-12-29T12:00:00Z"}}`
	serveAs(t, svc, "booking-svc", http.MethodPost, apptPath, body, "X-User-ID", "mallory")
	assert.Equal(t, "bff", svc.gotUser)
}

// The request log names the method, the path (ids only) and the status, never the query string
// or the body, which can carry a customer id or an address id.
func TestMiddleware_LogsEachRequestExceptTheProbesAndNoQueryString(t *testing.T) {
	var logs bytes.Buffer
	mux := http.NewServeMux()
	handler.New(&fakeService{appt: sampleAppt()}, stubAuth).Register(mux)
	for _, p := range []string{"/healthz", "/readyz", "/health"} {
		mux.HandleFunc("GET "+p, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	}
	h := handler.Middleware(mux, slog.New(slog.NewJSONHandler(&logs, nil)))

	for _, p := range []string{"/healthz", "/readyz", "/health"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, p, nil))
	}
	assert.Empty(t, logs.String(), "probes are not logged")

	req := httptest.NewRequest(http.MethodGet, apptPath+"/11111111-1111-4111-8111-111111111111?relatedEntity.id=ord-1", nil)
	req.Header.Set("X-Correlation-ID", "c-9")
	req.Header.Set("X-User-ID", "bob")
	req.Header.Set("Authorization", "Bearer operator")
	h.ServeHTTP(httptest.NewRecorder(), req)
	var line map[string]any
	require.NoError(t, json.Unmarshal(logs.Bytes(), &line))
	assert.Equal(t, "GET", line["method"])
	assert.Equal(t, apptPath+"/11111111-1111-4111-8111-111111111111", line["path"])
	assert.EqualValues(t, 200, line["status"])
	assert.Equal(t, "c-9", line["correlation_id"])
	assert.NotContains(t, line, "user", "the log does not carry a user the caller named")
	assert.NotContains(t, logs.String(), "ord-1")
}

func TestMiddleware_LogsTheStatusWrittenByTheHandlerEvenWithoutAnExplicitHeader(t *testing.T) {
	var logs bytes.Buffer
	h := handler.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("hi")) // implicit 200
	}), slog.New(slog.NewJSONHandler(&logs, nil)))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
	assert.Contains(t, logs.String(), `"status":200`)
}

// brokenWriter fails every body write, as a client that went away does.
type brokenWriter struct{ header http.Header }

func (b *brokenWriter) Header() http.Header       { return b.header }
func (b *brokenWriter) WriteHeader(int)           {}
func (b *brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestWriteFailureIsLoggedAndDoesNotPanic(t *testing.T) {
	mux := http.NewServeMux()
	handler.New(&fakeService{appt: sampleAppt()}, stubAuth).Register(mux)
	assert.NotPanics(t, func() {
		req := httptest.NewRequest(http.MethodGet, apptPath+"/11111111-1111-4111-8111-111111111111", nil)
		req.Header.Set("Authorization", "Bearer operator")
		mux.ServeHTTP(&brokenWriter{header: http.Header{}}, req)
	})
}

func TestMalformedIDs_AreRefusedBeforeTheService(t *testing.T) {
	svc := &fakeService{appt: sampleAppt(), wo: sampleWO()}
	patch := []string{"Content-Type", "application/json"}
	assertError(t, serve(t, svc, http.MethodGet, apptPath+"/abc", ""), 404, "notFound")
	assertError(t, serve(t, svc, http.MethodGet, woPath+"/abc", ""), 404, "notFound")
	assertError(t, serve(t, svc, http.MethodPatch, woPath+"/abc", `{"state":"completed"}`, patch...), 404, "notFound")
	assertError(t, serve(t, svc, http.MethodGet, woPath+"?appointment.id=abc", ""), 400, "badRequest")
	// Non-canonical spellings of a valid UUID name nothing either.
	for _, id := range []string{
		"11111111111141118111111111111111", "{11111111-1111-4111-8111-111111111111}",
		"urn:uuid:11111111-1111-4111-8111-111111111111", "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAAAA",
	} {
		assertError(t, serve(t, svc, http.MethodGet, apptPath+"/"+id, ""), 404, "notFound")
		assertError(t, serve(t, svc, http.MethodGet, woPath+"/"+id, ""), 404, "notFound")
		assertError(t, serve(t, svc, http.MethodPatch, woPath+"/"+id, `{"state":"completed"}`, patch...), 404, "notFound")
		assertError(t, serve(t, svc, http.MethodGet, woPath+"?appointment.id="+url.QueryEscape(id), ""), 400, "badRequest")
	}
	assert.Empty(t, svc.gotID, "the service was never called")
	assert.Empty(t, svc.gotState)
	assert.Equal(t, ports.WorkOrderFilter{}, svc.gotWos)
}

func (f *fakeService) ListTechnicians(context.Context) ([]domain.Technician, error) {
	return f.techs, f.err
}

func (f *fakeService) GetTechnician(_ context.Context, id string) (*domain.Technician, error) {
	f.gotID = id
	return f.tech, f.err
}

func (f *fakeService) CreateTechnician(_ context.Context, t domain.Technician) (*domain.Technician, error) {
	f.gotTech = t
	return f.tech, f.err
}

func (f *fakeService) UpdateTechnician(_ context.Context, t domain.Technician) (*domain.Technician, error) {
	f.gotTech = t
	return f.tech, f.err
}
