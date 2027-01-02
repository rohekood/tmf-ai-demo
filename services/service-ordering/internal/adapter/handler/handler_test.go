package handler_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	"tmf/services/service-ordering/internal/adapter/handler"
	"tmf/services/service-ordering/internal/core/domain"
)

const orderID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"

var (
	at      = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	errBoom = errors.New("boom")
)

func inProgressOrder() domain.Order {
	started := at
	return domain.Order{
		ID: orderID, ExternalID: "po-1", OrderID: "po-1", SagaID: "saga-1", CustomerID: "cust-1",
		State: domain.StateInProgress, CreatedAt: at, UpdatedAt: at, StartedAt: &started,
		Items: []domain.OrderItem{
			{
				ID: "i1.1", Action: "add", ProductOrderItemID: "i1", OfferingID: "PO_FIBER", SpecificationID: "CFS_HSI",
				SpecificationType: "CustomerFacingServiceSpecification", State: domain.StateInProgress,
				Characteristics: []domain.Characteristic{{Name: "QoS", Value: "BE"}},
				Relationships:   []domain.Relationship{{Type: "reliesOn", ItemID: "i1.2"}},
			},
			{ID: "i1.2", Action: "add", ProductOrderItemID: "i1", SpecificationID: "RFS_GPON", State: domain.StateInProgress},
		},
	}
}

// fakeSvc records the calls and answers with what the test set up.
type fakeSvc struct {
	order   domain.Order
	created bool
	err     error

	gotRequest    domain.OrderRequest
	gotTransition domain.TransitionRequest
	gotID         string
	gotAnswer     domain.ResourceAnswer
	gotResult     domain.ActivationResult
	gotCancelled  []string
	gotVisits     []domain.InstallationCommand
	gotRetries    []domain.RetryCommand
	gotRetryCtx   []context.Context
	gotFilter     domain.OrderFilter
	// gotUser is the audit user the context of the last create or transition carried; calls counts every use case call.
	gotUser any
	calls   int
}

func (f *fakeSvc) CreateOrder(ctx context.Context, r domain.OrderRequest) (domain.Order, bool, error) {
	f.calls++
	f.gotUser = ctx.Value(rabbitmq.ContextKeyUserID)
	f.gotRequest = r
	return f.order, f.created, f.err
}
func (f *fakeSvc) Transition(ctx context.Context, r domain.TransitionRequest) (domain.Order, error) {
	f.calls++
	f.gotUser = ctx.Value(rabbitmq.ContextKeyUserID)
	f.gotTransition = r
	return f.order, f.err
}
func (f *fakeSvc) ApplyResourceAnswer(_ context.Context, a domain.ResourceAnswer) error {
	f.gotAnswer = a
	return f.err
}
func (f *fakeSvc) ApplyActivationResult(_ context.Context, r domain.ActivationResult) error {
	f.gotResult = r
	return f.err
}
func (f *fakeSvc) CancelForProductOrder(_ context.Context, id string) error {
	f.gotCancelled = append(f.gotCancelled, id)
	return f.err
}
func (f *fakeSvc) RecordInstallation(_ context.Context, c domain.InstallationCommand) error {
	f.gotVisits = append(f.gotVisits, c)
	return f.err
}
func (f *fakeSvc) RetryFailedOrder(ctx context.Context, c domain.RetryCommand) error {
	f.gotRetries = append(f.gotRetries, c)
	f.gotRetryCtx = append(f.gotRetryCtx, ctx)
	return f.err
}
func (f *fakeSvc) GetOrder(_ context.Context, id string) (domain.Order, error) {
	f.calls++
	f.gotID = id
	return f.order, f.err
}
func (f *fakeSvc) ListOrders(_ context.Context, fl domain.OrderFilter) ([]domain.Order, int64, error) {
	f.calls++
	f.gotFilter = fl
	return []domain.Order{f.order}, 42, f.err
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
	return token("test-operator", handler.ScopeRead, handler.ScopeCreate, handler.ScopeUpdate, handler.ScopeCancel)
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

// createBody is what the order decomposition commands (docs/interfaces/order-decomposition.json).
const createBody = `{"externalId":"po-1","orderId":"po-1","sagaId":"saga-1","customerId":"cust-1","serviceOrderItem":[
	{"id":"i1.1","action":"add","productOrderItemId":"i1","offeringId":"PO_FIBER",
	 "service":{"serviceSpecification":{"id":"CFS_HSI","@referredType":"CustomerFacingServiceSpecification"},"serviceCharacteristic":[{"name":"QoS","value":"BE"}]},
	 "orderItemRelationship":[{"relationshipType":"reliesOn","orderItem":{"id":"i1.2"}}]},
	{"id":"i1.2","productOrderItemId":"i1","service":{"serviceSpecification":{"id":"RFS_GPON"}}}],"state":"ignored","id":"ignored"}`

func TestCreateOrder_AnswersWithTheOrder(t *testing.T) {
	svc := &fakeSvc{order: inProgressOrder(), created: true}

	rec := call(serve(svc), http.MethodPost, handler.OrderPath, createBody)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, handler.OrderPath+"/"+orderID, rec.Header().Get("Location"))
	assert.Equal(t, domain.OrderRequest{
		ExternalID: "po-1", OrderID: "po-1", SagaID: "saga-1", CustomerID: "cust-1",
		Items: []domain.ItemRequest{
			{
				ID: "i1.1", Action: "add", ProductOrderItemID: "i1", OfferingID: "PO_FIBER", SpecificationID: "CFS_HSI",
				SpecificationType: "CustomerFacingServiceSpecification",
				Characteristics:   []domain.Characteristic{{Name: "QoS", Value: "BE"}},
				Relationships:     []domain.Relationship{{Type: "reliesOn", ItemID: "i1.2"}},
			},
			{ID: "i1.2", ProductOrderItemID: "i1", SpecificationID: "RFS_GPON"},
		},
	}, svc.gotRequest)
	assert.JSONEq(t, `{"id":"`+orderID+`","href":"`+handler.OrderPath+`/`+orderID+`","externalId":"po-1","orderId":"po-1","sagaId":"saga-1","customerId":"cust-1",
		"state":"inProgress","orderDate":"2026-12-28T09:00:00Z","startDate":"2026-12-28T09:00:00Z","@type":"ServiceOrder","serviceOrderItem":[
		{"id":"i1.1","action":"add","state":"inProgress","productOrderItemId":"i1","offeringId":"PO_FIBER",
		 "service":{"serviceSpecification":{"id":"CFS_HSI","@referredType":"CustomerFacingServiceSpecification"},"serviceCharacteristic":[{"name":"QoS","value":"BE"}]},
		 "orderItemRelationship":[{"relationshipType":"reliesOn","orderItem":{"id":"i1.2"}}]},
		{"id":"i1.2","action":"add","state":"inProgress","productOrderItemId":"i1","service":{"serviceSpecification":{"id":"RFS_GPON"}}}]}`, rec.Body.String())
}

func TestCreateOrder_ARepeatIsA200WithoutLocation(t *testing.T) {
	rec := call(serve(&fakeSvc{order: inProgressOrder()}), http.MethodPost, handler.OrderPath, createBody)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, rec.Header().Get("Location"))
}

func TestOrderDatesAreReported(t *testing.T) {
	o := inProgressOrder()
	o.State, o.Reason, o.CancellationReason, o.CompletedAt, o.CancelledAt = domain.StateFailed, "why", "moved", &at, &at

	rec := call(serve(&fakeSvc{order: o}), http.MethodGet, handler.OrderPath+"/"+orderID, "")

	for _, want := range []string{`"reason":"why"`, `"cancellationReason":"moved"`, `"completionDate":"2026-12-28T09:00:00Z"`, `"cancellationDate":"2026-12-28T09:00:00Z"`} {
		assert.Contains(t, rec.Body.String(), want)
	}
}

func TestCreateOrder_Refusals(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		err    error
		status int
		code   string
	}{
		"not json":       {"{", nil, http.StatusBadRequest, "badRequest"},
		"two documents":  {`{} {}`, nil, http.StatusBadRequest, "badRequest"},
		"too large":      {`{"externalId":"` + strings.Repeat("x", 1<<20) + `"}`, nil, http.StatusRequestEntityTooLarge, "payloadTooLarge"},
		"invalid":        {createBody, domain.ErrInvalidRequest, http.StatusBadRequest, "invalidBody"},
		"internal error": {createBody, errBoom, http.StatusInternalServerError, "internalError"},
	} {
		t.Run(name, func(t *testing.T) {
			rec := call(serve(&fakeSvc{err: tc.err}), http.MethodPost, handler.OrderPath, tc.body)
			assert.Equal(t, tc.status, rec.Code)
			assert.Contains(t, rec.Body.String(), `"code":"`+tc.code+`"`)
			assert.NotContains(t, rec.Body.String(), "boom", "an internal cause is never sent to the client")
		})
	}
}

func TestPatchOrder(t *testing.T) {
	path := handler.OrderPath + "/" + orderID
	svc := &fakeSvc{order: inProgressOrder()}

	rec := call(serve(svc), http.MethodPatch, path, `{"state":"inProgress"}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, domain.TransitionRequest{Order: domain.OrderRef{ID: orderID}, To: "inProgress"}, svc.gotTransition)
	assert.Contains(t, rec.Body.String(), `"state":"inProgress"`)

	call(serve(svc), http.MethodPatch, path, `{"state":"failed","reason":"no capacity"}`)
	assert.Equal(t, domain.TransitionRequest{Order: domain.OrderRef{ID: orderID}, To: "failed", Reason: "no capacity"}, svc.gotTransition)

	call(serve(svc), http.MethodPatch, path, `{"state":"cancelled","cancellationReason":"moved","reason":"ignored"}`)
	assert.Equal(t, domain.TransitionRequest{Order: domain.OrderRef{ID: orderID}, To: "cancelled", Reason: "moved"}, svc.gotTransition)

	call(serve(svc), http.MethodPatch, path, `{"state":"cancelled","reason":"because"}`)
	assert.Equal(t, "because", svc.gotTransition.Reason, "without a cancellationReason, reason is used")

	assert.Equal(t, http.StatusBadRequest, call(serve(svc), http.MethodPatch, path, "[").Code)
	for _, body := range []string{`{"state":"inProgress","description":"new"}`, `{"state":"inProgress"}{"x":1}`, `{"state":"inProgress","requestedStartDate":"2026-01-01T00:00:00Z"}`, `{"state":"inProgress","note":[]}`} {
		strict := &fakeSvc{}
		rec = call(serve(strict), http.MethodPatch, path, body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, body)
		assert.Contains(t, rec.Body.String(), `"code":"badRequest"`)
		assert.Contains(t, rec.Body.String(), "PATCH accepts only state, reason and cancellationReason")
		assert.Equal(t, domain.TransitionRequest{}, strict.gotTransition, "an unknown field attempts no transition")
	}
	for _, body := range []string{
		`{"state":"inProgress","@type":"ServiceOrder"}`,
		`{"state":"inProgress","@baseType":"ServiceOrder","@schemaLocation":"https://x/y.json","href":"/h"}`,
		`{"state":"inProgress","id":"` + orderID + `"}`,
	} {
		meta := &fakeSvc{}
		rec = call(serve(meta), http.MethodPatch, path, body)
		assert.Equal(t, http.StatusOK, rec.Code, body)
		assert.Equal(t, domain.TransitionRequest{Order: domain.OrderRef{ID: orderID}, To: "inProgress"}, meta.gotTransition, body)
	}
	wrongID := &fakeSvc{}
	rec = call(serve(wrongID), http.MethodPatch, path, `{"state":"inProgress","id":"x"}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "id in the body is not the id in the path")
	assert.Equal(t, domain.TransitionRequest{}, wrongID.gotTransition)
	noState := &fakeSvc{}
	rec = call(serve(noState), http.MethodPatch, path, `{"reason":"only a reason"}`)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Body.String(), "state is required")
	assert.Equal(t, domain.TransitionRequest{}, noState.gotTransition, "no transition is attempted without a state")
	for err, status := range map[error]int{
		domain.ErrInvalidRequest: http.StatusBadRequest, domain.ErrNotFound: http.StatusNotFound,
		domain.ErrInvalidTransition: http.StatusConflict, errBoom: http.StatusInternalServerError,
	} {
		assert.Equal(t, status, call(serve(&fakeSvc{err: err}), http.MethodPatch, path, `{"state":"inProgress"}`).Code, err)
	}
	conflict := call(serve(&fakeSvc{err: fmt.Errorf("%w: completed to inProgress", domain.ErrInvalidTransition)}), http.MethodPatch, path, `{"state":"inProgress"}`)
	assert.Contains(t, conflict.Body.String(), `"code":"invalidTransition"`)

	for _, id := range []string{"nope", "7C9E6679-7425-40DE-944B-E07FC1F90AE7"} {
		bad := &fakeSvc{}
		assert.Equal(t, http.StatusNotFound, call(serve(bad), http.MethodPatch, handler.OrderPath+"/"+id, `{"state":"inProgress"}`).Code)
		assert.Empty(t, bad.gotTransition.To, "%s must not reach the use case", id)
	}
}

func TestCancelOrder(t *testing.T) {
	cancelled := inProgressOrder()
	cancelled.State, cancelled.CancellationReason, cancelled.CancelledAt = domain.StateCancelled, "moved", &at
	svc := &fakeSvc{order: cancelled}

	rec := call(serve(svc), http.MethodPost, handler.CancelPath, `{"serviceOrder":{"id":"`+orderID+`","externalId":""},"cancellationReason":"moved"}`)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, domain.TransitionRequest{Order: domain.OrderRef{ID: orderID}, To: "cancelled", Reason: "moved"}, svc.gotTransition)
	assert.JSONEq(t, `{"id":"`+orderID+`","state":"done","cancellationReason":"moved",
		"effectiveCancellationDate":"2026-12-28T09:00:00Z","@type":"CancelServiceOrder",
		"serviceOrder":{"id":"`+orderID+`","href":"`+handler.OrderPath+`/`+orderID+`","externalId":"po-1"}}`, rec.Body.String())

	byExternal := &fakeSvc{order: cancelled}
	call(serve(byExternal), http.MethodPost, handler.CancelPath, `{"serviceOrder":{"externalId":"po-1"}}`)
	assert.Equal(t, domain.OrderRef{ExternalID: "po-1"}, byExternal.gotTransition.Order)

	assert.Equal(t, http.StatusBadRequest, call(serve(svc), http.MethodPost, handler.CancelPath, "[").Code)
	assert.Equal(t, http.StatusNotFound, call(serve(&fakeSvc{err: domain.ErrNotFound}), http.MethodPost, handler.CancelPath, "{}").Code)
	assert.Equal(t, http.StatusConflict, call(serve(&fakeSvc{err: domain.ErrInvalidTransition}), http.MethodPost, handler.CancelPath, "{}").Code)
}

func TestGetOrder(t *testing.T) {
	svc := &fakeSvc{order: inProgressOrder()}

	rec := call(serve(svc), http.MethodGet, handler.OrderPath+"/"+orderID, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, orderID, svc.gotID)
	assert.Contains(t, rec.Body.String(), `"state":"inProgress"`)

	assert.Equal(t, http.StatusNotFound, call(serve(&fakeSvc{err: domain.ErrNotFound}), http.MethodGet, handler.OrderPath+"/"+orderID, "").Code)
	assert.Equal(t, http.StatusInternalServerError, call(serve(&fakeSvc{err: errBoom}), http.MethodGet, handler.OrderPath+"/"+orderID, "").Code)
}

// A path id that is not a canonical lower-case UUID names nothing: 404 without a lookup.
func TestGetOrder_MalformedIDsAreNotFoundWithoutALookup(t *testing.T) {
	for _, id := range []string{"nope", "7C9E6679-7425-40DE-944B-E07FC1F90AE7", "7c9e6679742540de944be07fc1f90ae7",
		"%7B7c9e6679-7425-40de-944b-e07fc1f90ae7%7D", "urn:uuid:7c9e6679-7425-40de-944b-e07fc1f90ae7"} {
		svc := &fakeSvc{}
		rec := call(serve(svc), http.MethodGet, handler.OrderPath+"/"+id, "")
		assert.Equal(t, http.StatusNotFound, rec.Code, id)
		assert.Empty(t, svc.gotID, "%s must not reach the use case", id)
	}
}

func TestListOrders(t *testing.T) {
	svc := &fakeSvc{order: inProgressOrder()}

	rec := call(serve(svc), http.MethodGet, handler.OrderPath+"?externalId=po-1&orderId=po-1&state=inProgress&offset=2&limit=5", "")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "42", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, domain.OrderFilter{ExternalID: "po-1", OrderID: "po-1", State: "inProgress", Offset: 2, Limit: 5}, svc.gotFilter)
	assert.Contains(t, rec.Body.String(), `"externalId":"po-1"`)

	call(serve(svc), http.MethodGet, handler.OrderPath, "")
	assert.Equal(t, domain.OrderFilter{Limit: 100}, svc.gotFilter, "paging defaults")
	for _, q := range []string{"offset=-1", "offset=x", "limit=0", "limit=501", "limit=x"} {
		assert.Equal(t, http.StatusBadRequest, call(serve(svc), http.MethodGet, handler.OrderPath+"?"+q, "").Code, q)
	}
	assert.Equal(t, http.StatusInternalServerError, call(serve(&fakeSvc{err: errBoom}), http.MethodGet, handler.OrderPath, "").Code)
}

func TestUnknownPathIsAJSON404(t *testing.T) {
	rec := call(serve(&fakeSvc{}), http.MethodGet, "/nope", "")

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), `"code":"notFound"`)
}

func TestEvents_Create(t *testing.T) {
	svc := &fakeSvc{order: inProgressOrder(), created: true}
	ev := handler.NewEvents(svc)

	require.NoError(t, ev.HandleCreate(context.Background(), []byte(createBody)))
	assert.Equal(t, "po-1", svc.gotRequest.ExternalID)
	assert.Len(t, svc.gotRequest.Items, 2)

	err := ev.HandleCreate(context.Background(), []byte("not json"))
	assert.True(t, rabbitmq.IsPermanent(err), "a command that is not JSON is dead-lettered")

	svc.err = domain.ErrInvalidRequest
	assert.True(t, rabbitmq.IsPermanent(ev.HandleCreate(context.Background(), []byte(createBody))), "an invalid order can never be processed")

	svc.err = errBoom
	err = ev.HandleCreate(context.Background(), []byte(createBody))
	assert.ErrorIs(t, err, errBoom)
	assert.False(t, rabbitmq.IsPermanent(err), "any other failure is retried")
}

// completedEvent and failedEvent are evt.resource.order.completed and .failed as Resource
// Allocation publishes them (docs/interfaces/resource-allocation.json).
const completedEvent = `{"resourceOrder":{"id":"3f2b8a52-5c1e-4a0b-9d0a-6a1d2f1c0b11","externalId":"so-1:i1.2","state":"completed",
	"orderItem":[{"id":"1","action":"add","state":"completed","resource":{"id":"p1","name":"OLT-01/1/1","resourceSpecification":{"id":"RS_PORT"}}}]}}`

const failedEvent = `{"resourceOrder":{"id":"3f2b8a52-5c1e-4a0b-9d0a-6a1d2f1c0b11","externalId":"so-1:i1.2","state":"failed",
	"reason":"no free resource of RS_ONT in the pool"}}`

func TestEvents_ResourceAnswers(t *testing.T) {
	ctx := context.Background()
	svc := &fakeSvc{}
	ev := handler.NewEvents(svc)

	require.NoError(t, ev.HandleResourceCompleted(ctx, []byte(completedEvent)))
	assert.Equal(t, domain.ResourceAnswer{ExternalID: "so-1:i1.2", State: domain.RequestCompleted}, svc.gotAnswer)

	require.NoError(t, ev.HandleResourceFailed(ctx, []byte(failedEvent)))
	assert.Equal(t, domain.ResourceAnswer{ExternalID: "so-1:i1.2", State: domain.RequestFailed, Reason: "no free resource of RS_ONT in the pool"}, svc.gotAnswer)

	for name, h := range map[string]func(context.Context, []byte) error{"completed": ev.HandleResourceCompleted, "failed": ev.HandleResourceFailed} {
		assert.True(t, rabbitmq.IsPermanent(h(ctx, []byte("not json"))), name+": not JSON is dead-lettered")

		svc.err = domain.ErrInvalidRequest
		assert.True(t, rabbitmq.IsPermanent(h(ctx, []byte(`{}`))), name+": an event naming no order is dead-lettered")

		svc.err = errBoom
		err := h(ctx, []byte(completedEvent))
		assert.ErrorIs(t, err, errBoom)
		assert.False(t, rabbitmq.IsPermanent(err), name+": any other failure is retried")
		svc.err = nil
	}
}

// The events of Service Activation (docs/interfaces/service-activation.json).
const (
	activationCompletedEvent = `{"serviceActivation":{"id":"a-1","externalId":"so-1:i1.2","serviceOrderId":"so-1","itemId":"i1.2","state":"completed",
		"configurationRef":"mock-nms:so-1:i1.2","serviceTest":{"result":"passed","detail":"ok"}}}`
	activationFailedEvent = `{"serviceActivation":{"id":"a-1","externalId":"so-1:i1.2","serviceOrderId":"so-1","itemId":"i1.2","state":"failed",
		"reason":"post-activation test failed: no sync","rolledBack":true,"serviceTest":{"result":"failed","detail":"no sync"}}}`
)

func TestEvents_ActivationResults(t *testing.T) {
	ctx := context.Background()
	svc := &fakeSvc{}
	ev := handler.NewEvents(svc)

	require.NoError(t, ev.HandleActivationCompleted(ctx, []byte(activationCompletedEvent)))
	assert.Equal(t, domain.ActivationResult{ExternalID: "so-1:i1.2", State: domain.ActivationCompleted}, svc.gotResult)

	require.NoError(t, ev.HandleActivationFailed(ctx, []byte(activationFailedEvent)))
	assert.Equal(t, domain.ActivationResult{ExternalID: "so-1:i1.2", State: domain.ActivationFailed, Reason: "post-activation test failed: no sync"}, svc.gotResult)

	for name, h := range map[string]func(context.Context, []byte) error{"completed": ev.HandleActivationCompleted, "failed": ev.HandleActivationFailed} {
		assert.True(t, rabbitmq.IsPermanent(h(ctx, []byte("not json"))), name+": not JSON is dead-lettered")

		svc.err = domain.ErrInvalidRequest
		assert.True(t, rabbitmq.IsPermanent(h(ctx, []byte(`{}`))), name+": an event naming no activation is dead-lettered")

		svc.err = errBoom
		err := h(ctx, []byte(activationCompletedEvent))
		assert.ErrorIs(t, err, errBoom)
		assert.False(t, rabbitmq.IsPermanent(err), name+": any other failure is retried")
		svc.err = nil
	}
}

// cancelledEvent is evt.order.management.cancelled as Order Management publishes it
// (docs/interfaces/order-management.json).
func cancelledEvent(result string) []byte {
	return []byte(`{"sagaId":"3f2b8a52-5c1e-4a0b-9d0a-6a1d2f1c0b11","orderId":"po-1","customerId":"cust-1","result":"` + result + `"}`)
}

func TestEvents_ProductOrderCancelled(t *testing.T) {
	ctx := context.Background()
	svc := &fakeSvc{}
	ev := handler.NewEvents(svc)

	require.NoError(t, ev.HandleProductOrderCancelled(ctx, cancelledEvent("cancelled")))
	require.NoError(t, ev.HandleProductOrderCancelled(ctx, cancelledEvent("already_cancelled")))
	assert.Equal(t, []string{"po-1", "po-1"}, svc.gotCancelled, "both results mean the product order is cancelled")

	svc.gotCancelled = nil
	for _, result := range []string{"not_found", "", "something-new"} {
		require.NoError(t, ev.HandleProductOrderCancelled(ctx, cancelledEvent(result)), result)
	}
	assert.Empty(t, svc.gotCancelled, "an event that cancelled no order cancels no service order")

	assert.True(t, rabbitmq.IsPermanent(ev.HandleProductOrderCancelled(ctx, []byte("not json"))), "not JSON is dead-lettered")

	svc.err = domain.ErrInvalidRequest
	assert.True(t, rabbitmq.IsPermanent(ev.HandleProductOrderCancelled(ctx, []byte(`{"result":"cancelled"}`))), "a cancel naming no order is dead-lettered")

	svc.err = errBoom
	err := ev.HandleProductOrderCancelled(ctx, cancelledEvent("cancelled"))
	assert.ErrorIs(t, err, errBoom)
	assert.False(t, rabbitmq.IsPermanent(err), "any other failure is retried")
}

func TestHandleInstallationCompleted_RecordsTheVisitAndSortsFailuresIntoRetryOrDeadLetter(t *testing.T) {
	ctx := context.Background()
	svc := &fakeSvc{}
	ev := handler.NewEvents(svc)
	payload := `{"sagaId":"s","orderId":"po-1","customerId":"c","state":"completed","workOrderId":"wo-1","appointmentId":"ap-1","date":"2026-12-30T10:00:00Z"}`

	require.NoError(t, ev.HandleInstallationCompleted(ctx, []byte(payload)))
	assert.Equal(t, []domain.InstallationCommand{{OrderID: "po-1", WorkOrderID: "wo-1", CompletedAt: time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)}}, svc.gotVisits)

	assert.True(t, rabbitmq.IsPermanent(ev.HandleInstallationCompleted(ctx, []byte("not json"))), "not JSON is dead-lettered")

	svc.err = domain.ErrInvalidRequest
	assert.True(t, rabbitmq.IsPermanent(ev.HandleInstallationCompleted(ctx, []byte(`{"workOrderId":"wo-1"}`))), "a visit naming no order is dead-lettered")

	svc.err = errBoom
	err := ev.HandleInstallationCompleted(ctx, []byte(payload))
	assert.ErrorIs(t, err, errBoom)
	assert.False(t, rabbitmq.IsPermanent(err), "any other failure is retried")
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

	// Without headers a correlation id is generated; probes are not logged.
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
	req := httptest.NewRequest(http.MethodGet, handler.OrderPath, nil)
	req.Header.Set("Authorization", "Bearer "+operatorToken())
	serve(&fakeSvc{}).ServeHTTP(brokenWriter{rec}, req)

	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestEvents_DeactivationResults(t *testing.T) {
	ctx := context.Background()
	svc := &fakeSvc{}
	ev := handler.NewEvents(svc)
	completed := `{"serviceDeactivation":{"externalId":"so-2:1.2","state":"completed"}}`
	failed := `{"serviceDeactivation":{"externalId":"so-2:1.2","state":"failed","reason":"NMS refused"}}`

	require.NoError(t, ev.HandleDeactivationCompleted(ctx, []byte(completed)))
	assert.Equal(t, domain.ActivationResult{ExternalID: "so-2:1.2", State: domain.ActivationCompleted, Deactivation: true}, svc.gotResult)

	require.NoError(t, ev.HandleDeactivationFailed(ctx, []byte(failed)))
	assert.Equal(t, domain.ActivationResult{ExternalID: "so-2:1.2", State: domain.ActivationFailed, Reason: "NMS refused", Deactivation: true}, svc.gotResult)

	for name, h := range map[string]func(context.Context, []byte) error{"completed": ev.HandleDeactivationCompleted, "failed": ev.HandleDeactivationFailed} {
		assert.True(t, rabbitmq.IsPermanent(h(ctx, []byte("not json"))), name+": not JSON is dead-lettered")
		svc.err = domain.ErrInvalidRequest
		assert.True(t, rabbitmq.IsPermanent(h(ctx, []byte(`{}`))), name+": an event naming no deactivation is dead-lettered")
		svc.err = errBoom
		err := h(ctx, []byte(completed))
		assert.ErrorIs(t, err, errBoom)
		assert.False(t, rabbitmq.IsPermanent(err), name+": any other failure is retried")
		svc.err = nil
	}
}

func TestCreateOrder_ADeleteItemNamesTheItemItTerminates(t *testing.T) {
	deleted := inProgressOrder()
	deleted.Items = []domain.OrderItem{{ID: "1.1", Action: domain.ActionDelete, State: domain.StateInProgress, SpecificationID: "CFS_HSI",
		Terminates: &domain.Target{OrderID: "po-1", ItemID: "i1.1"}}}
	svc := &fakeSvc{order: deleted, created: true}
	body := `{"externalId":"term-1","serviceOrderItem":[{"id":"1.1","action":"delete","service":{"serviceSpecification":{"id":"CFS_HSI"}},
		"terminates":{"orderId":"po-1","itemId":"i1.1"}}]}`

	rec := call(serve(svc), http.MethodPost, handler.OrderPath, body)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, &domain.Target{OrderID: "po-1", ItemID: "i1.1"}, svc.gotRequest.Items[0].Terminates)
	assert.Contains(t, rec.Body.String(), `"terminates":{"orderId":"po-1","itemId":"i1.1"}`)
}
