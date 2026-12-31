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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth"
	"tmf/pkg/rabbitmq"
	"tmf/services/resource-allocation/internal/adapter/handler"
	"tmf/services/resource-allocation/internal/core/domain"
)

const orderID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"

var (
	at      = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	errBoom = errors.New("boom")
)

func completedOrder() domain.Order {
	done := at
	return domain.Order{
		ID: orderID, ExternalID: "rfs-1", State: domain.StateCompleted, CreatedAt: at, UpdatedAt: at, CompletedAt: &done,
		Items: []domain.OrderItem{
			{UID: "u1", ID: "1", Action: "add", SpecificationID: "RS_PORT", State: domain.StateCompleted, Resource: &domain.Allocation{ID: "p1", Value: "OLT-01/1/1"}},
			{UID: "u2", ID: "2", Action: "add", SpecificationID: "RS_VLAN", State: domain.StateFailed, Reason: "why"},
		},
	}
}

// fakeSvc records the calls and answers with what the test set up.
type fakeSvc struct {
	order   domain.Order
	created bool
	err     error

	gotRequest domain.OrderRequest
	gotCancel  domain.CancelRequest
	gotID      string
	gotFilter  domain.OrderFilter

	pool                           *domain.Pool
	gotSpec, gotValue, gotResource string
	gotResourceFilter              domain.PoolResourceFilter

	// calls counts the use case calls, user is the audit user the last one carried.
	calls int
	user  string
}

func (f *fakeSvc) note(ctx context.Context) {
	f.calls++
	f.user, _ = ctx.Value(rabbitmq.ContextKeyUserID).(string)
}

func (f *fakeSvc) CreateOrder(ctx context.Context, r domain.OrderRequest) (domain.Order, bool, error) {
	f.note(ctx)
	f.gotRequest = r
	return f.order, f.created, f.err
}
func (f *fakeSvc) CancelOrder(ctx context.Context, r domain.CancelRequest) (domain.Order, error) {
	f.note(ctx)
	f.gotCancel = r
	return f.order, f.err
}
func (f *fakeSvc) GetOrder(ctx context.Context, id string) (domain.Order, error) {
	f.note(ctx)
	f.gotID = id
	return f.order, f.err
}
func (f *fakeSvc) ListOrders(ctx context.Context, fl domain.OrderFilter) ([]domain.Order, int64, error) {
	f.note(ctx)
	f.gotFilter = fl
	return []domain.Order{f.order}, 42, f.err
}
func (f *fakeSvc) ListSpecifications(ctx context.Context) ([]domain.Specification, error) {
	f.note(ctx)
	return []domain.Specification{{ID: "RS_PORT", Name: "Port", Type: "port"}, {ID: "RS_VLAN", Name: "VLAN", Type: "vlan"}}, f.err
}
func (f *fakeSvc) GetSpecification(ctx context.Context, id string) (domain.Specification, error) {
	f.note(ctx)
	return domain.Specification{ID: id, Name: "Port", Type: "port", Description: "d"}, f.err
}
func (f *fakeSvc) ListPools(ctx context.Context) ([]domain.Pool, error) {
	f.note(ctx)
	return []domain.Pool{{SpecificationID: "RS_PORT", Name: "Port", Total: 8, Allocated: 3}}, f.err
}
func (f *fakeSvc) GetPool(ctx context.Context, id string) (domain.Pool, error) {
	f.note(ctx)
	if f.pool != nil {
		return *f.pool, f.err
	}
	return domain.Pool{SpecificationID: id, Name: "Port", Total: 8, Allocated: 3}, f.err
}

func (f *fakeSvc) ListPoolResources(ctx context.Context, spec string, fl domain.PoolResourceFilter) ([]domain.PoolResource, int64, error) {
	f.note(ctx)
	f.gotSpec, f.gotResourceFilter = spec, fl
	return []domain.PoolResource{poolResource()}, 9, f.err
}
func (f *fakeSvc) AddPoolResource(ctx context.Context, spec, value string) (domain.PoolResource, error) {
	f.note(ctx)
	f.gotSpec, f.gotValue = spec, value
	return poolResource(), f.err
}
func (f *fakeSvc) RetirePoolResource(ctx context.Context, spec, id string) (domain.PoolResource, error) {
	f.note(ctx)
	f.gotSpec, f.gotResource = spec, id
	r := poolResource()
	r.RetiredAt = &at
	return r, f.err
}

const resourceID = "0b5d9d1e-5c28-4a5e-a1b6-1d6a8a2f7c11"

func poolResource() domain.PoolResource {
	return domain.PoolResource{ID: resourceID, SpecificationID: "RS_PORT", Value: "OLT-02/1/1"}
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

// call sends the request as a caller holding every scope of the API.
func call(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	return callAs(h, allScopesToken(), method, path, body)
}

// callAs sends the request with the bearer token tok (none when empty).
func callAs(h http.Handler, tok, method, path, body string) *httptest.ResponseRecorder {
	return callAsHeader(h, tok, method, path, body, "", "")
}

// callAsHeader is callAs with one more request header (none when its name is empty).
func callAsHeader(h http.Handler, tok, method, path, body, header, value string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if header != "" {
		req.Header.Set(header, value)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

const createBody = `{"externalId":"rfs-1","orderItem":[
	{"id":"1","action":"add","resource":{"resourceSpecification":{"id":"RS_PORT"}}},
	{"resource":{"resourceSpecification":{"id":"RS_VLAN"}}}],"state":"ignored","id":"ignored"}`

func TestCreateOrder_AnswersWithTheOrder(t *testing.T) {
	svc := &fakeSvc{order: completedOrder(), created: true}

	rec := call(serve(svc), http.MethodPost, handler.OrderPath, createBody)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, handler.OrderPath+"/"+orderID, rec.Header().Get("Location"))
	assert.Equal(t, domain.OrderRequest{ExternalID: "rfs-1", Items: []domain.ItemRequest{
		{ID: "1", Action: "add", SpecificationID: "RS_PORT"}, {SpecificationID: "RS_VLAN"},
	}}, svc.gotRequest)
	assert.JSONEq(t, `{"id":"`+orderID+`","href":"`+handler.OrderPath+`/`+orderID+`","externalId":"rfs-1","state":"completed",
		"orderDate":"2026-12-28T09:00:00Z","completionDate":"2026-12-28T09:00:00Z","@type":"ResourceOrder","orderItem":[
		{"id":"1","action":"add","state":"completed","resource":{"id":"p1","name":"OLT-01/1/1","resourceSpecification":{"id":"RS_PORT","href":"`+handler.SpecificationPath+`/RS_PORT"}}},
		{"id":"2","action":"add","state":"failed","reason":"why","resource":{"resourceSpecification":{"id":"RS_VLAN","href":"`+handler.SpecificationPath+`/RS_VLAN"}}}]}`, rec.Body.String())
}

func TestCreateOrder_ARepeatIsA200WithoutLocation(t *testing.T) {
	rec := call(serve(&fakeSvc{order: completedOrder()}), http.MethodPost, handler.OrderPath, createBody)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, rec.Header().Get("Location"))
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

func TestCreateOrder_ContentionIs503WithRetryAfter(t *testing.T) {
	err := fmt.Errorf("%w: the pool kept changing", domain.ErrAllocationContended)

	rec := call(serve(&fakeSvc{err: err}), http.MethodPost, handler.OrderPath, createBody)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.Equal(t, "1", rec.Header().Get("Retry-After"))
	assert.Contains(t, rec.Body.String(), `"code":"contended"`)
	assert.NotContains(t, rec.Body.String(), "kept changing", "an internal cause is never sent to the client")
}

func TestCreateOrder_InventoryDeadlineIs504WithRetryAfter(t *testing.T) {
	err := fmt.Errorf("%w: no answer within 10s: %w", domain.ErrInventoryUnavailable, context.DeadlineExceeded)

	rec := call(serve(&fakeSvc{err: err}), http.MethodPost, handler.OrderPath, createBody)

	assert.Equal(t, http.StatusGatewayTimeout, rec.Code)
	assert.Equal(t, "10", rec.Header().Get("Retry-After"))
	assert.Contains(t, rec.Body.String(), `"code":"inventoryTimeout"`)
	assert.NotContains(t, rec.Body.String(), "10s", "an internal cause is never sent to the client")
}

func TestCancelOrder(t *testing.T) {
	cancelled := completedOrder()
	cancelled.State, cancelled.CancellationReason, cancelled.CancelledAt = domain.StateCancelled, "moved", &at
	svc := &fakeSvc{order: cancelled}

	rec := call(serve(svc), http.MethodPost, handler.CancelPath, `{"resourceOrder":{"id":"`+orderID+`","externalId":""},"cancellationReason":"moved"}`)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, domain.CancelRequest{Order: domain.OrderRef{ID: orderID}, Reason: "moved"}, svc.gotCancel)
	assert.JSONEq(t, `{"id":"`+orderID+`","href":"`+handler.CancelPath+`/`+orderID+`","state":"cancelled","cancellationReason":"moved",
		"effectiveCancellationDate":"2026-12-28T09:00:00Z","@type":"CancelResourceOrder",
		"resourceOrder":{"id":"`+orderID+`","href":"`+handler.OrderPath+`/`+orderID+`","externalId":"rfs-1"}}`, rec.Body.String())

	byExternal := &fakeSvc{order: cancelled}
	call(serve(byExternal), http.MethodPost, handler.CancelPath, `{"resourceOrder":{"externalId":"rfs-1"}}`)
	assert.Equal(t, domain.OrderRef{ExternalID: "rfs-1"}, byExternal.gotCancel.Order)

	assert.Equal(t, http.StatusBadRequest, call(serve(svc), http.MethodPost, handler.CancelPath, "[").Code)
	assert.Equal(t, http.StatusNotFound, call(serve(&fakeSvc{err: domain.ErrNotFound}), http.MethodPost, handler.CancelPath, "{}").Code)
}

// The delete action over REST: the cancellation names the items to give back, and answers the
// state of each, with the order's own state (completed while another item holds a resource).
func TestCancelOrder_TheDeleteActionNamesItems(t *testing.T) {
	partial := completedOrder()
	partial.Items[0].State, partial.Items[0].CancelledAt, partial.Items[0].CancellationReason = domain.StateCancelled, &at, "moved"
	svc := &fakeSvc{order: partial}

	rec := call(serve(svc), http.MethodPost, handler.CancelPath,
		`{"resourceOrder":{"id":"`+orderID+`"},"cancellationReason":"moved","orderItem":[{"id":"1","action":"delete"},{"id":"2"}]}`)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, domain.CancelRequest{
		Order: domain.OrderRef{ID: orderID}, Reason: "moved",
		Items: []domain.ItemRelease{{ID: "1", Action: "delete"}, {ID: "2"}},
	}, svc.gotCancel)
	assert.JSONEq(t, `{"id":"`+orderID+`","href":"`+handler.CancelPath+`/`+orderID+`","state":"completed",
		"@type":"CancelResourceOrder","resourceOrder":{"id":"`+orderID+`","href":"`+handler.OrderPath+`/`+orderID+`","externalId":"rfs-1"},
		"orderItem":[{"id":"1","action":"delete","state":"cancelled","cancellationReason":"moved","cancellationDate":"2026-12-28T09:00:00Z"},
		             {"id":"2","action":"delete","state":"failed"}]}`, rec.Body.String())

	// The order, read back, shows the item cancelled with the resource it held.
	read := call(serve(svc), http.MethodGet, handler.OrderPath+"/"+orderID, "")
	require.Equal(t, http.StatusOK, read.Code)
	assert.Contains(t, read.Body.String(), `"state":"cancelled","cancellationReason":"moved","cancellationDate":"2026-12-28T09:00:00Z","resource":{"id":"p1","name":"OLT-01/1/1"`)
}

func TestEvents_CancelWithItems(t *testing.T) {
	svc := &fakeSvc{order: completedOrder()}
	ev := handler.NewEvents(svc)

	require.NoError(t, ev.HandleCancel(context.Background(), []byte(`{"resourceOrder":{"externalId":"rfs-1"},"orderItem":[{"id":"2","action":"delete"}]}`)))
	assert.Equal(t, domain.CancelRequest{Order: domain.OrderRef{ExternalID: "rfs-1"}, Items: []domain.ItemRelease{{ID: "2", Action: "delete"}}}, svc.gotCancel)

	svc.err = domain.ErrNotFound
	assert.NoError(t, ev.HandleCancel(context.Background(), []byte(`{"resourceOrder":{"externalId":"rfs-1"},"orderItem":[{"id":"zz"}]}`)),
		"an unknown order or item is dropped: nothing is held for it and a retry would not change that")
}

func TestGetOrder(t *testing.T) {
	svc := &fakeSvc{order: completedOrder()}

	rec := call(serve(svc), http.MethodGet, handler.OrderPath+"/"+orderID, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, orderID, svc.gotID)
	assert.Contains(t, rec.Body.String(), `"state":"completed"`)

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
	svc := &fakeSvc{order: completedOrder()}

	rec := call(serve(svc), http.MethodGet, handler.OrderPath+"?externalId=rfs-1&state=completed&offset=2&limit=5", "")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "42", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, domain.OrderFilter{ExternalID: "rfs-1", State: "completed", Offset: 2, Limit: 5}, svc.gotFilter)
	assert.Contains(t, rec.Body.String(), `"externalId":"rfs-1"`)

	call(serve(svc), http.MethodGet, handler.OrderPath, "")
	assert.Equal(t, domain.OrderFilter{Limit: 100}, svc.gotFilter, "paging defaults")
	for _, q := range []string{"offset=-1", "offset=x", "limit=0", "limit=501", "limit=x"} {
		assert.Equal(t, http.StatusBadRequest, call(serve(svc), http.MethodGet, handler.OrderPath+"?"+q, "").Code, q)
	}
	assert.Equal(t, http.StatusInternalServerError, call(serve(&fakeSvc{err: errBoom}), http.MethodGet, handler.OrderPath, "").Code)
}

func TestCatalogAndPools(t *testing.T) {
	h := serve(&fakeSvc{})

	rec := call(h, http.MethodGet, handler.SpecificationPath, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "2", rec.Header().Get("X-Total-Count"))
	assert.Contains(t, rec.Body.String(), `"@type":"PhysicalResourceSpecification"`)
	assert.Contains(t, rec.Body.String(), `"@type":"LogicalResourceSpecification"`, "a VLAN id is a logical resource")

	rec = call(h, http.MethodGet, handler.SpecificationPath+"/RS_PORT", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"id":"RS_PORT","href":"`+handler.SpecificationPath+`/RS_PORT","name":"Port","description":"d","lifecycleStatus":"Active","category":"port","@type":"PhysicalResourceSpecification"}`, rec.Body.String())

	rec = call(h, http.MethodGet, handler.PoolPath, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "1", rec.Header().Get("X-Total-Count"))
	rec = call(h, http.MethodGet, handler.PoolPath+"/RS_PORT", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.JSONEq(t, `{"id":"RS_PORT","href":"`+handler.PoolPath+`/RS_PORT","name":"Port","@type":"ResourcePool",
		"resourceSpecification":{"id":"RS_PORT","href":"`+handler.SpecificationPath+`/RS_PORT"},"capacity":{"total":8,"allocated":3,"available":5,"retired":0,"low":false}}`, rec.Body.String())

	failing := serve(&fakeSvc{err: errBoom})
	for _, p := range []string{handler.SpecificationPath, handler.SpecificationPath + "/x", handler.PoolPath, handler.PoolPath + "/x"} {
		assert.Equal(t, http.StatusInternalServerError, call(failing, http.MethodGet, p, "").Code, p)
	}
	missing := serve(&fakeSvc{err: domain.ErrNotFound})
	assert.Equal(t, http.StatusNotFound, call(missing, http.MethodGet, handler.PoolPath+"/x", "").Code)
}

func TestUnknownPathIsAJSON404(t *testing.T) {
	rec := call(serve(&fakeSvc{}), http.MethodGet, "/nope", "")

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Contains(t, rec.Body.String(), `"code":"notFound"`)
}

func TestEvents_Create(t *testing.T) {
	svc := &fakeSvc{order: completedOrder(), created: true}
	ev := handler.NewEvents(svc)

	require.NoError(t, ev.HandleCreate(context.Background(), []byte(createBody)))
	assert.Equal(t, "rfs-1", svc.gotRequest.ExternalID)
	assert.Len(t, svc.gotRequest.Items, 2)

	err := ev.HandleCreate(context.Background(), []byte("not json"))
	assert.True(t, rabbitmq.IsPermanent(err), "a command that is not JSON is dead-lettered")

	svc.err = domain.ErrInvalidRequest
	assert.True(t, rabbitmq.IsPermanent(ev.HandleCreate(context.Background(), []byte(createBody))), "an invalid order can never be processed")

	svc.err = errBoom
	err = ev.HandleCreate(context.Background(), []byte(createBody))
	assert.ErrorIs(t, err, errBoom)
	assert.False(t, rabbitmq.IsPermanent(err), "any other failure is retried")

	svc.err = fmt.Errorf("%w: no answer within 10s: %w", domain.ErrInventoryUnavailable, context.DeadlineExceeded)
	err = ev.HandleCreate(context.Background(), []byte(createBody))
	require.ErrorIs(t, err, domain.ErrInventoryUnavailable)
	assert.False(t, rabbitmq.IsPermanent(err), "an inventory timeout is retried")
}

func TestEvents_Cancel(t *testing.T) {
	svc := &fakeSvc{order: completedOrder()}
	ev := handler.NewEvents(svc)

	require.NoError(t, ev.HandleCancel(context.Background(), []byte(`{"resourceOrder":{"externalId":"rfs-1"},"cancellationReason":"moved"}`)))
	assert.Equal(t, domain.CancelRequest{Order: domain.OrderRef{ExternalID: "rfs-1"}, Reason: "moved"}, svc.gotCancel)

	assert.True(t, rabbitmq.IsPermanent(ev.HandleCancel(context.Background(), []byte("[]"))))

	svc.err = domain.ErrNotFound
	assert.NoError(t, ev.HandleCancel(context.Background(), []byte(`{"resourceOrder":{"id":"`+orderID+`"}}`)), "an unknown order is dropped")

	svc.err = domain.ErrInvalidRequest
	assert.True(t, rabbitmq.IsPermanent(ev.HandleCancel(context.Background(), []byte(`{}`))))

	svc.err = errBoom
	assert.ErrorIs(t, ev.HandleCancel(context.Background(), []byte(`{}`)), errBoom)

	svc.err = fmt.Errorf("%w: no answer within 10s: %w", domain.ErrInventoryUnavailable, context.DeadlineExceeded)
	err := ev.HandleCancel(context.Background(), []byte(`{}`))
	require.ErrorIs(t, err, domain.ErrInventoryUnavailable)
	assert.False(t, rabbitmq.IsPermanent(err), "an inventory timeout is retried")
}

func TestMiddleware_CarriesTheCorrelationIdAndLogsTheRequest(t *testing.T) {
	var logs bytes.Buffer
	var gotCtx context.Context
	h := handler.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCtx = r.Context()
		w.WriteHeader(http.StatusTeapot)
	}), slog.New(slog.NewJSONHandler(&logs, nil)))

	req := httptest.NewRequest(http.MethodGet, "/x?secret=1", nil)
	req.Header.Set(rabbitmq.HeaderCorrelationID, "corr-1")
	req.Header.Set(rabbitmq.HeaderUserID, "alice")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, "corr-1", rec.Header().Get(rabbitmq.HeaderCorrelationID))
	assert.Equal(t, "corr-1", gotCtx.Value(rabbitmq.ContextKeyCorrelationID))
	assert.Nil(t, gotCtx.Value(rabbitmq.ContextKeyUserID), "X-User-ID is not the audit user")
	assert.Contains(t, logs.String(), `"status":418`)
	assert.NotContains(t, logs.String(), "alice")
	assert.NotContains(t, logs.String(), "secret", "only the path is logged")

	// Without headers a correlation id is generated probes are not logged.
	logs.Reset()
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	assert.Len(t, rec.Header().Get(rabbitmq.HeaderCorrelationID), 36)
	assert.Nil(t, gotCtx.Value(rabbitmq.ContextKeyUserID))
	assert.Empty(t, logs.String())
}

type brokenWriter struct{ http.ResponseWriter }

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestWriteJSON_ALostClientIsOnlyLogged(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, handler.PoolPath, nil)
	req.Header.Set("Authorization", "Bearer "+allScopesToken())
	serve(&fakeSvc{}).ServeHTTP(brokenWriter{rec}, req)

	assert.Equal(t, http.StatusOK, rec.Code)
}

func TestPoolAdministration_AddsAResource(t *testing.T) {
	svc := &fakeSvc{}

	rec := call(serve(svc), http.MethodPost, handler.PoolPath+"/RS_PORT/resource", `{"name":"OLT-02/1/1","id":"ignored"}`)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	href := handler.PoolPath + "/RS_PORT/resource/" + resourceID
	assert.Equal(t, href, rec.Header().Get("Location"))
	assert.Equal(t, "RS_PORT", svc.gotSpec)
	assert.Equal(t, "OLT-02/1/1", svc.gotValue)
	assert.JSONEq(t, `{"id":"`+resourceID+`","href":"`+href+`","name":"OLT-02/1/1","allocated":false,"retired":false,"@type":"PoolResource",
		"resourceSpecification":{"id":"RS_PORT","href":"`+handler.SpecificationPath+`/RS_PORT"}}`, rec.Body.String())
}

func TestPoolAdministration_RefusalsOfAnAdd(t *testing.T) {
	path := handler.PoolPath + "/RS_PORT/resource"
	assert.Equal(t, http.StatusBadRequest, call(serve(&fakeSvc{}), http.MethodPost, path, "{").Code)
	for name, tc := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"invalid name":    {domain.ErrInvalidRequest, http.StatusBadRequest, "invalidBody"},
		"unknown pool":    {domain.ErrNotFound, http.StatusNotFound, "notFound"},
		"already in pool": {fmt.Errorf("%w: x is in the pool", domain.ErrConflict), http.StatusConflict, "conflict"},
		"the inventory of record administers its pools": {fmt.Errorf("%w: the pools are administered elsewhere", domain.ErrNotSupported), http.StatusNotImplemented, "notSupported"},
		"internal": {errBoom, http.StatusInternalServerError, "internalError"},
	} {
		t.Run(name, func(t *testing.T) {
			rec := call(serve(&fakeSvc{err: tc.err}), http.MethodPost, path, `{"name":"x"}`)
			assert.Equal(t, tc.status, rec.Code)
			assert.Contains(t, rec.Body.String(), `"code":"`+tc.code+`"`)
		})
	}
}

func TestPoolAdministration_RetiresAResource(t *testing.T) {
	svc := &fakeSvc{}

	rec := call(serve(svc), http.MethodPost, handler.PoolPath+"/RS_PORT/resource/"+resourceID+"/retire", "")

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "RS_PORT", svc.gotSpec)
	assert.Equal(t, resourceID, svc.gotResource)
	assert.Contains(t, rec.Body.String(), `"retired":true`)
	assert.Contains(t, rec.Body.String(), `"retirementDate":"2026-12-28T09:00:00Z"`)

	missing := &fakeSvc{}
	for _, id := range []string{"nope", strings.ToUpper(resourceID)} {
		rec = call(serve(missing), http.MethodPost, handler.PoolPath+"/RS_PORT/resource/"+id+"/retire", "")
		assert.Equal(t, http.StatusNotFound, rec.Code, id)
	}
	assert.Empty(t, missing.gotResource, "a malformed id never reaches the use case")
	assert.Equal(t, http.StatusNotFound, call(serve(&fakeSvc{err: domain.ErrNotFound}), http.MethodPost, handler.PoolPath+"/RS_PORT/resource/"+resourceID+"/retire", "").Code)
	assert.Equal(t, http.StatusInternalServerError, call(serve(&fakeSvc{err: errBoom}), http.MethodPost, handler.PoolPath+"/RS_PORT/resource/"+resourceID+"/retire", "").Code)
}

func TestPoolAdministration_ListsTheResources(t *testing.T) {
	svc := &fakeSvc{}

	rec := call(serve(svc), http.MethodGet, handler.PoolPath+"/RS_PORT/resource?state=retired&offset=1&limit=5", "")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "9", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, domain.PoolResourceFilter{State: "retired", Offset: 1, Limit: 5}, svc.gotResourceFilter)
	assert.Contains(t, rec.Body.String(), `"name":"OLT-02/1/1"`)

	call(serve(svc), http.MethodGet, handler.PoolPath+"/RS_PORT/resource", "")
	assert.Equal(t, domain.PoolResourceFilter{Limit: 100}, svc.gotResourceFilter)
	assert.Equal(t, http.StatusBadRequest, call(serve(svc), http.MethodGet, handler.PoolPath+"/RS_PORT/resource?limit=0", "").Code)
	assert.Equal(t, http.StatusBadRequest, call(serve(&fakeSvc{err: domain.ErrInvalidRequest}), http.MethodGet, handler.PoolPath+"/RS_PORT/resource?state=x", "").Code)
	assert.Equal(t, http.StatusNotFound, call(serve(&fakeSvc{err: domain.ErrNotFound}), http.MethodGet, handler.PoolPath+"/RS_GHOST/resource", "").Code)
}

func TestPoolCapacity_ShowsRetiredAndTheLowAlert(t *testing.T) {
	svc := &fakeSvc{pool: &domain.Pool{SpecificationID: "RS_PORT", Total: 5, Allocated: 4, Retired: 3}}

	rec := call(serve(svc), http.MethodGet, handler.PoolPath+"/RS_PORT", "")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"capacity":{"total":5,"allocated":4,"available":1,"retired":3,"low":true}`)
}
