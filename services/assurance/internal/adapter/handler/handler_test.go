package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth"
	"tmf/pkg/apiauth/apiauthtest"
	"tmf/pkg/rabbitmq"
	"tmf/services/assurance/internal/adapter/handler"
	"tmf/services/assurance/internal/core/domain"
)

const ticketID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"

var (
	at      = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	errBoom = errors.New("boom")
)

func sampleTicket() domain.Ticket {
	resolved, due, breached := at.Add(time.Hour), at.Add(8*time.Hour), at.Add(9*time.Hour)
	return domain.Ticket{
		ID: ticketID, Name: "n", Description: "d", Severity: "major", TicketType: "fulfilmentFallout", Source: "serviceOrderFailed",
		Status: domain.StatusResolved, OrderID: "po-1", ServiceOrderID: "so-1", SagaID: "saga-1", CustomerID: "cust-1",
		StatusChangeReason: "why", Resolution: "fixed", ResolutionCode: "retry", CreatedAt: at, UpdatedAt: resolved, ResolvedAt: &resolved,
		ExpectedResolutionDate: &due, SLABreachedAt: &breached,
	}
}

// fakeSvc records what the handlers pass to the use case and answers with its canned values.
type fakeSvc struct {
	ticket    domain.Ticket
	created   bool
	err       error
	gotReq    domain.TicketRequest
	gotTrans  domain.TransitionRequest
	gotID     string
	gotFilter domain.TicketFilter
	opened    int
	// gotUser is the audit user the context of the last call carried.
	gotUser any
}

func (f *fakeSvc) OpenTicket(ctx context.Context, r domain.TicketRequest) (domain.Ticket, bool, error) {
	f.gotUser = ctx.Value(rabbitmq.ContextKeyUserID)
	f.gotReq = r
	f.opened++
	return f.ticket, f.created, f.err
}

func (f *fakeSvc) Transition(ctx context.Context, r domain.TransitionRequest) (domain.Ticket, error) {
	f.gotUser = ctx.Value(rabbitmq.ContextKeyUserID)
	f.gotTrans = r
	return f.ticket, f.err
}

func (f *fakeSvc) GetTicket(_ context.Context, id string) (domain.Ticket, error) {
	f.gotID = id
	return f.ticket, f.err
}

func (f *fakeSvc) ListTickets(_ context.Context, fl domain.TicketFilter) ([]domain.Ticket, int64, error) {
	f.gotFilter = fl
	return []domain.Ticket{f.ticket}, 42, f.err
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

// operatorToken holds every scope the API checks: the token the helpers send unless a test says otherwise.
func operatorToken() string {
	return token("test-operator", handler.ScopeRead, handler.ScopeCreate, handler.ScopeUpdate)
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

// call is callAs the operator.
func call(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	return callAs(h, operatorToken(), method, path, body)
}

// callAs sends the request with the bearer token tok (none when empty).
func callAs(h http.Handler, tok, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestCreateTicket_OpensAManualTicketWithDefaults(t *testing.T) {
	svc := &fakeSvc{ticket: sampleTicket()}

	rec := call(serve(svc), http.MethodPost, handler.TicketPath,
		`{"name":"Router dead","description":"d","orderId":"po-1","serviceOrderId":"so-1","sagaId":"s","customerId":"c","status":"ignored","id":"ignored"}`)

	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, handler.TicketPath+"/"+ticketID, rec.Header().Get("Location"))
	assert.Equal(t, domain.TicketRequest{
		Name: "Router dead", Description: "d", Severity: "minor", TicketType: "general", Source: "manual",
		OrderID: "po-1", ServiceOrderID: "so-1", SagaID: "s", CustomerID: "c",
	}, svc.gotReq)

	var got map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "TroubleTicket", got["@type"])
	assert.Equal(t, handler.TicketPath+"/"+ticketID, got["href"])
	assert.Equal(t, "resolved", got["status"])
	assert.Equal(t, "2026-12-28T10:00:00Z", got["resolutionDate"])
	assert.Equal(t, "2026-12-28T09:00:00Z", got["creationDate"])
	assert.Equal(t, "fixed", got["resolution"])
	assert.Equal(t, "2026-12-28T17:00:00Z", got["expectedResolutionDate"])
	assert.Equal(t, "2026-12-28T18:00:00Z", got["slaBreachDate"])
	assert.Equal(t, []any{
		map[string]any{"id": "po-1", "role": "productOrder", "@referredType": "ProductOrder"},
		map[string]any{"id": "so-1", "role": "serviceOrder", "@referredType": "ServiceOrder"},
	}, got["relatedEntity"])

	call(serve(svc), http.MethodPost, handler.TicketPath, `{"name":"x","severity":"critical","ticketType":"hardware"}`)
	assert.Equal(t, "critical", svc.gotReq.Severity)
	assert.Equal(t, "hardware", svc.gotReq.TicketType)
}

func TestTicketWithoutDatesOrOrdersOmitsThem(t *testing.T) {
	tk := sampleTicket()
	tk.ResolvedAt, tk.OrderID, tk.ServiceOrderID = nil, "", ""
	tk.ExpectedResolutionDate, tk.SLABreachedAt = nil, nil

	rec := call(serve(&fakeSvc{ticket: tk}), http.MethodGet, handler.TicketPath+"/"+ticketID, "")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.NotContains(t, rec.Body.String(), "resolutionDate")
	assert.NotContains(t, rec.Body.String(), "expectedResolutionDate")
	assert.NotContains(t, rec.Body.String(), "slaBreachDate")
	assert.NotContains(t, rec.Body.String(), "relatedEntity")
}

func TestCreateTicket_Refusals(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		err    error
		status int
		code   string
	}{
		"not json":       {"{", nil, http.StatusBadRequest, "badRequest"},
		"two documents":  {`{} {}`, nil, http.StatusBadRequest, "badRequest"},
		"too large":      {`{"name":"` + strings.Repeat("x", 1<<20) + `"}`, nil, http.StatusRequestEntityTooLarge, "payloadTooLarge"},
		"invalid":        {`{"name":""}`, domain.ErrInvalidRequest, http.StatusBadRequest, "invalidBody"},
		"internal error": {`{"name":"x"}`, errBoom, http.StatusInternalServerError, "internalError"},
	} {
		t.Run(name, func(t *testing.T) {
			rec := call(serve(&fakeSvc{err: tc.err}), http.MethodPost, handler.TicketPath, tc.body)
			assert.Equal(t, tc.status, rec.Code)
			assert.Contains(t, rec.Body.String(), `"code":"`+tc.code+`"`)
			assert.NotContains(t, rec.Body.String(), "boom", "an internal cause is never sent to the client")
		})
	}
}

func TestPatchTicket(t *testing.T) {
	path := handler.TicketPath + "/" + ticketID
	svc := &fakeSvc{ticket: sampleTicket()}

	rec := call(serve(svc), http.MethodPatch, path,
		`{"status":"resolved","statusChangeReason":"why","resolution":"fixed","resolutionCode":"retry","name":"ignored"}`)

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, domain.TransitionRequest{ID: ticketID, To: "resolved", Reason: "why", Resolution: "fixed", ResolutionCode: "retry"}, svc.gotTrans)

	for name, tc := range map[string]struct {
		path, body string
		err        error
		status     int
	}{
		"malformed id":       {handler.TicketPath + "/nope", `{}`, nil, http.StatusNotFound},
		"not json":           {path, `{`, nil, http.StatusBadRequest},
		"invalid":            {path, `{}`, domain.ErrInvalidRequest, http.StatusBadRequest},
		"unknown ticket":     {path, `{}`, domain.ErrNotFound, http.StatusNotFound},
		"forbidden move":     {path, `{}`, domain.ErrInvalidTransition, http.StatusConflict},
		"unexpected failure": {path, `{}`, errBoom, http.StatusInternalServerError},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.status, call(serve(&fakeSvc{err: tc.err}), http.MethodPatch, tc.path, tc.body).Code)
		})
	}
}

func TestGetTicket(t *testing.T) {
	svc := &fakeSvc{ticket: sampleTicket()}
	rec := call(serve(svc), http.MethodGet, handler.TicketPath+"/"+ticketID, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, ticketID, svc.gotID)

	assert.Equal(t, http.StatusNotFound, call(serve(&fakeSvc{err: domain.ErrNotFound}), http.MethodGet, handler.TicketPath+"/"+ticketID, "").Code)
}

func TestGetTicket_MalformedIDsAreNotFoundWithoutALookup(t *testing.T) {
	for _, id := range []string{"nope", "7C9E6679-7425-40DE-944B-E07FC1F90AE7", "7c9e6679742540de944be07fc1f90ae7",
		"%7B7c9e6679-7425-40de-944b-e07fc1f90ae7%7D", "urn:uuid:7c9e6679-7425-40de-944b-e07fc1f90ae7"} {
		svc := &fakeSvc{}
		rec := call(serve(svc), http.MethodGet, handler.TicketPath+"/"+id, "")
		assert.Equal(t, http.StatusNotFound, rec.Code, id)
		assert.Empty(t, svc.gotID, "%s must not reach the use case", id)
	}
}

func TestListTickets(t *testing.T) {
	svc := &fakeSvc{ticket: sampleTicket()}

	rec := call(serve(svc), http.MethodGet, handler.TicketPath+"?status=resolved&source=orderHeld&orderId=po-1&serviceOrderId=so-1&customerId=c&offset=2&limit=5", "")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "42", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, domain.TicketFilter{Status: "resolved", Source: "orderHeld", OrderID: "po-1", ServiceOrderID: "so-1", CustomerID: "c", Offset: 2, Limit: 5}, svc.gotFilter)
	assert.Contains(t, rec.Body.String(), `"orderId":"po-1"`)

	call(serve(svc), http.MethodGet, handler.TicketPath, "")
	assert.Equal(t, domain.TicketFilter{Limit: 100}, svc.gotFilter, "paging defaults")
	for _, q := range []string{"offset=-1", "offset=x", "limit=0", "limit=501", "limit=x"} {
		assert.Equal(t, http.StatusBadRequest, call(serve(svc), http.MethodGet, handler.TicketPath+"?"+q, "").Code, q)
	}
	assert.Equal(t, http.StatusInternalServerError, call(serve(&fakeSvc{err: errBoom}), http.MethodGet, handler.TicketPath, "").Code)
}

func TestUnknownPathIsAJSON404(t *testing.T) {
	rec := call(serve(&fakeSvc{}), http.MethodGet, "/nope", "")

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), `"code":"notFound"`)
}

func TestTheAuditUserIsTheTokenSubject(t *testing.T) {
	svc := &fakeSvc{ticket: sampleTicket()}
	h := serve(svc)

	rec := callAs(h, token("auth0|op-7", handler.ScopeCreate), http.MethodPost, handler.TicketPath, `{"name":"x"}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "auth0|op-7", svc.gotUser)

	// X-User-ID names nobody: the subject stays the audit user.
	req := httptest.NewRequest(http.MethodPatch, handler.TicketPath+"/"+ticketID, strings.NewReader(`{"status":"inProgress"}`))
	req.Header.Set("Authorization", "Bearer "+token("svc-client", handler.ScopeUpdate))
	req.Header.Set(rabbitmq.HeaderUserID, "mallory")
	h.ServeHTTP(httptest.NewRecorder(), req)
	assert.Equal(t, "svc-client", svc.gotUser)
}

func TestEvents_ServiceOrderStateChanged(t *testing.T) {
	failed := `{"serviceOrder":{"id":"so-1","externalId":"po-1","orderId":"","sagaId":"saga-1","customerId":"cust-1","state":"failed","reason":"no capacity"}}`
	svc := &fakeSvc{}
	e := handler.NewEvents(svc)

	require.NoError(t, e.HandleServiceOrderStateChanged(context.Background(), []byte(failed)))
	assert.Equal(t, "serviceOrder:so-1", svc.gotReq.SourceKey)
	assert.Equal(t, "po-1", svc.gotReq.OrderID, "the externalId is the product order when orderId is absent")
	assert.Equal(t, "cust-1", svc.gotReq.CustomerID)
	assert.Contains(t, svc.gotReq.Description, "no capacity")

	// Every other state is somebody else's business: no ticket, no error.
	svc.opened = 0
	for _, state := range []string{"acknowledged", "inProgress", "completed", "cancelled", ""} {
		require.NoError(t, e.HandleServiceOrderStateChanged(context.Background(), []byte(`{"serviceOrder":{"id":"so-1","state":"`+state+`"}}`)), state)
	}
	assert.Zero(t, svc.opened)

	// A repeated event is answered by the use case, and is not an error.
	require.NoError(t, handler.NewEvents(&fakeSvc{created: false}).HandleServiceOrderStateChanged(context.Background(), []byte(failed)))
}

func TestEvents_JeopardyAlert(t *testing.T) {
	alert := `{"serviceOrderJeopardyAlert":{"id":"comp-1","jeopardyType":"compensationFailed","exception":"deactivationFailed","message":"device refused",` +
		`"name":"n","serviceOrder":{"id":"so-1","@referredType":"ServiceOrder"},"serviceOrderItemId":"i-1","activationExternalId":"act-1"}}`
	svc := &fakeSvc{}
	e := handler.NewEvents(svc)

	require.NoError(t, e.HandleJeopardyAlert(context.Background(), []byte(alert)))
	assert.Equal(t, 1, svc.opened)
	assert.Equal(t, "compensation:comp-1", svc.gotReq.SourceKey)
	assert.Equal(t, "so-1", svc.gotReq.ServiceOrderID)
	for _, want := range []string{"so-1", "i-1", "act-1", "device refused", "deactivationFailed"} {
		assert.Contains(t, svc.gotReq.Description, want)
	}

	// Another jeopardyType is not this service's business.
	svc.opened = 0
	require.NoError(t, e.HandleJeopardyAlert(context.Background(), []byte(`{"serviceOrderJeopardyAlert":{"id":"a","jeopardyType":"lateStart","serviceOrder":{"id":"so-1"}}}`)))
	assert.Zero(t, svc.opened)

	// A repeated alert is answered by the use case (nothing new), not an error.
	require.NoError(t, handler.NewEvents(&fakeSvc{created: false}).HandleJeopardyAlert(context.Background(), []byte(alert)))
}

func TestEvents_JeopardyAlertFailures(t *testing.T) {
	ctx := context.Background()
	e := handler.NewEvents(&fakeSvc{err: domain.ErrInvalidRequest})
	for name, err := range map[string]error{
		"not json":      e.HandleJeopardyAlert(ctx, []byte(`{`)),
		"no id":         e.HandleJeopardyAlert(ctx, []byte(`{"serviceOrderJeopardyAlert":{"jeopardyType":"compensationFailed","serviceOrder":{"id":"so-1"}}}`)),
		"use case says": e.HandleJeopardyAlert(ctx, []byte(`{"serviceOrderJeopardyAlert":{"id":"a","jeopardyType":"compensationFailed","serviceOrder":{"id":"so-1"}}}`)),
	} {
		require.Error(t, err, name)
		assert.True(t, rabbitmq.IsPermanent(err), name)
	}
	err := handler.NewEvents(&fakeSvc{err: errBoom}).HandleJeopardyAlert(ctx, []byte(`{"serviceOrderJeopardyAlert":{"id":"a","jeopardyType":"compensationFailed","serviceOrder":{"id":"so-1"}}}`))
	assert.ErrorIs(t, err, errBoom)
	assert.False(t, rabbitmq.IsPermanent(err))
}

func TestEvents_AnEventThatCanNeverBeProcessedIsDeadLettered(t *testing.T) {
	e := handler.NewEvents(&fakeSvc{err: domain.ErrInvalidRequest})
	ctx := context.Background()
	for name, err := range map[string]error{
		"order: not json":      e.HandleServiceOrderStateChanged(ctx, []byte(`{`)),
		"order: no id":         e.HandleServiceOrderStateChanged(ctx, []byte(`{"serviceOrder":{"state":"failed"}}`)),
		"order: use case says": e.HandleServiceOrderStateChanged(ctx, []byte(`{"serviceOrder":{"id":"so-1","state":"failed"}}`)),
		"held: not json":       e.HandleOrderHeld(ctx, []byte(`{`)),
		"held: no order":       e.HandleOrderHeld(ctx, []byte(`{"sagaId":"s"}`)),
		"held: use case says":  e.HandleOrderHeld(ctx, []byte(`{"orderId":"o-1"}`)),
	} {
		require.Error(t, err, name)
		assert.True(t, rabbitmq.IsPermanent(err), name)
	}
}

func TestEvents_AnyOtherFailureIsRetried(t *testing.T) {
	e := handler.NewEvents(&fakeSvc{err: errBoom})

	err := e.HandleOrderHeld(context.Background(), []byte(`{"orderId":"o-1"}`))
	assert.ErrorIs(t, err, errBoom)
	assert.False(t, rabbitmq.IsPermanent(err))
	err = e.HandleServiceOrderStateChanged(context.Background(), []byte(`{"serviceOrder":{"id":"so-1","state":"failed"}}`))
	assert.ErrorIs(t, err, errBoom)
	assert.False(t, rabbitmq.IsPermanent(err))
}

func TestEvents_OrderHeld(t *testing.T) {
	svc := &fakeSvc{}

	require.NoError(t, handler.NewEvents(svc).HandleOrderHeld(context.Background(),
		[]byte(`{"sagaId":"saga-1","orderId":"o-1","customerId":"c-1","reasons":["LOW_SCORE","NEW_CUSTOMER"]}`)))

	assert.Equal(t, "order:o-1:held", svc.gotReq.SourceKey)
	assert.Equal(t, "saga-1", svc.gotReq.SagaID)
	assert.Equal(t, "c-1", svc.gotReq.CustomerID)
	assert.Contains(t, svc.gotReq.Description, "LOW_SCORE, NEW_CUSTOMER")
}

func TestMiddleware_CarriesTheCorrelationAndLogsTheRequest(t *testing.T) {
	var logs bytes.Buffer
	var gotCtx context.Context
	h := handler.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCtx = r.Context()
		w.WriteHeader(http.StatusTeapot)
	}), slog.New(slog.NewJSONHandler(&logs, nil)))

	req := httptest.NewRequest(http.MethodGet, "/x?secret=1", nil)
	req.Header.Set(rabbitmq.HeaderCorrelationID, "corr-1")
	req.Header.Set(rabbitmq.HeaderUserID, "alice") // a header the caller sets names nobody
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, "corr-1", rec.Header().Get(rabbitmq.HeaderCorrelationID))
	assert.Equal(t, "corr-1", gotCtx.Value(rabbitmq.ContextKeyCorrelationID))
	assert.Nil(t, gotCtx.Value(rabbitmq.ContextKeyUserID), "X-User-ID is ignored")
	assert.Contains(t, logs.String(), `"status":418`)
	assert.NotContains(t, logs.String(), "alice")
	assert.NotContains(t, logs.String(), "secret", "only the path is logged")

	// Without headers a correlation id is generated and no user is carried; probes are not logged.
	logs.Reset()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Len(t, rec.Header().Get(rabbitmq.HeaderCorrelationID), 36)
	assert.Empty(t, logs.String())
}

type brokenWriter struct{ http.ResponseWriter }

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestWriteJSON_ALostClientIsOnlyLogged(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, handler.TicketPath, nil)
	req.Header.Set("Authorization", "Bearer "+operatorToken())
	serve(&fakeSvc{ticket: sampleTicket()}).ServeHTTP(brokenWriter{rec}, req)

	assert.Equal(t, http.StatusOK, rec.Code)
}
