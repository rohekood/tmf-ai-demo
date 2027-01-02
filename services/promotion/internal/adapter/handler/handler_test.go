package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"tmf/services/promotion/internal/adapter/handler"
	"tmf/services/promotion/internal/core/domain"
	"tmf/services/promotion/internal/core/ports"
)

const offering = "5b7e0d0a-0000-4000-8000-000000000001"

// testIssuer is the token issuer the handler under test trusts, started by TestMain.
var testIssuer *apiauthtest.Issuer

func TestMain(m *testing.M) {
	var stop func()
	testIssuer, stop = apiauthtest.Start()
	code := m.Run()
	stop()
	os.Exit(code)
}

func token(sub string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: sub, Scopes: scopes})
}

// fakeSvc records what the handler passed and answers with what the test set.
type fakeSvc struct {
	promotion *domain.Promotion
	list      []*domain.Promotion
	total     int
	err       error

	called   string
	gotID    string
	gotNew   domain.Promotion
	gotPatch domain.Patch
	gotList  ports.ListFilter
	gotUser  any
}

func (f *fakeSvc) Create(ctx context.Context, p domain.Promotion) (*domain.Promotion, error) {
	f.called, f.gotNew, f.gotUser = "create", p, ctx.Value(rabbitmq.ContextKeyUserID)
	return f.promotion, f.err
}

func (f *fakeSvc) Get(_ context.Context, id string) (*domain.Promotion, error) {
	f.called, f.gotID = "get", id
	return f.promotion, f.err
}

func (f *fakeSvc) List(_ context.Context, fl ports.ListFilter) ([]*domain.Promotion, int, error) {
	f.called, f.gotList = "list", fl
	return f.list, f.total, f.err
}

func (f *fakeSvc) Patch(ctx context.Context, id string, p domain.Patch) (*domain.Promotion, error) {
	f.called, f.gotID, f.gotPatch, f.gotUser = "patch", id, p, ctx.Value(rabbitmq.ContextKeyUserID)
	return f.promotion, f.err
}

func (f *fakeSvc) Delete(ctx context.Context, id string) error {
	f.called, f.gotID, f.gotUser = "delete", id, ctx.Value(rabbitmq.ContextKeyUserID)
	return f.err
}

func serve(svc *fakeSvc) http.Handler {
	authn, err := apiauth.New(testIssuer.Config())
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	handler.New(svc, authn).Register(mux)
	return mux
}

// With no authenticator the API is never open: every path, a valid token or not, is a 503.
func TestWithoutAnAuthenticatorEveryPathIs503(t *testing.T) {
	mux := http.NewServeMux()
	handler.New(&fakeSvc{}, nil).Register(mux)
	for _, op := range operations {
		for _, tok := range []string{"", token("s", handler.ScopeRead, handler.ScopeWrite)} {
			rec := do(mux, tok, op.method, op.path, op.body)
			assert.Equal(t, http.StatusServiceUnavailable, rec.Code, "%s %s", op.method, op.path)
			assert.Contains(t, rec.Body.String(), "AUTH_ISSUER_URL")
		}
	}
	assert.Equal(t, http.StatusServiceUnavailable, do(mux, "", http.MethodGet, "/nope", "").Code)
}

func stored() *domain.Promotion {
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	prio := 2
	return &domain.Promotion{
		ID: "p-1", Name: "Winter 15", Description: "15 % off", PromotionType: domain.TypeDiscount,
		LifecycleStatus: domain.StatusRelease,
		ValidFor:        domain.TimePeriod{StartDateTime: &start, EndDateTime: &end},
		LastUpdate:      time.Date(2027, 1, 1, 0, 0, 0, 123456000, time.UTC),
		Patterns: []domain.Pattern{{Name: "w", Priority: &prio, Actions: []domain.Action{
			{Type: domain.ActionPercentage, Value: "15", OfferingID: offering},
			{Type: domain.ActionPercentage, Value: "15", OfferingID: "5b7e0d0a-0000-4000-8000-000000000002"},
		}}},
	}
}

func do(h http.Handler, tok, method, target, body string, headers ...string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	h.ServeHTTP(rec, req)
	return rec
}

func reader() string { return token("reader", handler.ScopeRead) }
func writer() string { return token("writer", handler.ScopeWrite) }

const createBody = `{"name":"Winter 15","lifecycleStatus":"release",
 "validFor":{"startDateTime":"2027-01-01T01:00:00+01:00","endDateTime":"2027-03-01T00:00:00Z"},
 "pattern":[{"name":"w","priority":2,"criteriaGroup":[],"action":[
   {"actionType":"percentage","actionValue":"15","actionEntityRef":{"id":"` + offering + `","@referredType":"ProductOffering"}}]}]}`

// ---- authentication and scopes ----

var operations = []struct{ method, path, body, scope string }{
	{http.MethodGet, handler.BasePath, "", handler.ScopeRead},
	{http.MethodGet, handler.BasePath + "/p-1", "", handler.ScopeRead},
	{http.MethodPost, handler.BasePath, createBody, handler.ScopeWrite},
	{http.MethodPatch, handler.BasePath + "/p-1", `{"name":"x"}`, handler.ScopeWrite},
	{http.MethodDelete, handler.BasePath + "/p-1", "", handler.ScopeWrite},
}

func TestEveryPathRefusesARequestWithoutAValidToken(t *testing.T) {
	good := reader()
	wrongAudience := testIssuer.Token(apiauthtest.Claims{Sub: "x", Audience: "other", Scopes: []string{handler.ScopeRead, handler.ScopeWrite}})
	paths := append([]struct{ method, path, body, scope string }{
		{http.MethodGet, "/no/such/path", "", ""}, {http.MethodGet, "/", "", ""}}, operations...)
	for _, tok := range []string{"", "forged", apiauthtest.Tamper(good), wrongAudience} {
		for _, op := range paths {
			svc := &fakeSvc{promotion: stored()}
			rec := do(serve(svc), tok, op.method, op.path, op.body, "Content-Type", "application/json")
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "%q %s %s", tok, op.method, op.path)
			assert.Empty(t, svc.called, "the use case was never called")
		}
	}
}

func TestATokenWithoutTheScopeIsForbiddenBeforeTheRequestIsRead(t *testing.T) {
	for _, op := range operations {
		other := handler.ScopeRead
		if op.scope == handler.ScopeRead {
			other = handler.ScopeWrite
		}
		for name, tok := range map[string]string{"no scope": token("s"), "the other scope": token("s", other), "unrelated": token("s", "order:read")} {
			svc := &fakeSvc{promotion: stored()}
			// A body that would be a 400 if it were read: the scope is checked first.
			rec := do(serve(svc), tok, op.method, op.path, "{not json", "Content-Type", "application/json")
			assert.Equal(t, http.StatusForbidden, rec.Code, "%s %s %s", name, op.method, op.path)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), op.scope)
			assert.Contains(t, rec.Body.String(), op.scope)
			assert.Empty(t, svc.called)
		}
	}
}

func TestTheAuthenticatedSubjectIsTheAuditUser_NotAHeader(t *testing.T) {
	svc := &fakeSvc{promotion: stored()}
	rec := do(serve(svc), writer(), http.MethodPost, handler.BasePath, createBody, "X-User-ID", "mallory")
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, "writer", svc.gotUser)

	rec = do(serve(svc), writer(), http.MethodPatch, handler.BasePath+"/p-1", `{}`, "Content-Type", "application/json", "X-User-ID", "mallory")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "writer", svc.gotUser)
	rec = do(serve(svc), writer(), http.MethodDelete, handler.BasePath+"/p-1", "", "X-User-ID", "mallory")
	require.Equal(t, http.StatusNoContent, rec.Code)
	assert.Equal(t, "writer", svc.gotUser)
}

// ---- create ----

func TestCreate_PassesTheTMFBodyAndAnswers201WithIdHrefLastUpdate(t *testing.T) {
	svc := &fakeSvc{promotion: stored()}
	rec := do(serve(svc), writer(), http.MethodPost, handler.BasePath, createBody)

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, handler.BasePath+"/p-1", rec.Header().Get("Location"))
	assert.JSONEq(t, `{
	  "id":"p-1","href":"`+handler.BasePath+`/p-1","name":"Winter 15","description":"15 % off",
	  "promotionType":"Discount","lifecycleStatus":"release","@type":"Promotion",
	  "lastUpdate":"2027-01-01T00:00:00.123456Z",
	  "validFor":{"startDateTime":"2027-01-01T00:00:00Z","endDateTime":"2027-03-01T00:00:00Z"},
	  "pattern":[{"name":"w","priority":2,"criteriaGroup":[],"action":[
	    {"actionType":"percentage","actionValue":"15","actionEntityRef":{"id":"`+offering+`","@referredType":"ProductOffering"}},
	    {"actionType":"percentage","actionValue":"15","actionEntityRef":{"id":"5b7e0d0a-0000-4000-8000-000000000002","@referredType":"ProductOffering"}}]}]
	}`, rec.Body.String())

	got := svc.gotNew
	assert.Equal(t, "Winter 15", got.Name)
	assert.Equal(t, domain.StatusRelease, got.LifecycleStatus)
	require.NotNil(t, got.ValidFor.StartDateTime)
	assert.Equal(t, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), *got.ValidFor.StartDateTime, "normalised to UTC")
	require.Len(t, got.Patterns, 1)
	assert.Equal(t, []domain.Action{{Type: domain.ActionPercentage, Value: "15", OfferingID: offering}}, got.Patterns[0].Actions)
	assert.Equal(t, 0, got.Patterns[0].Criteria)
	assert.False(t, got.Patterns[0].HasValidFor)
}

func TestCreate_OmitsAnEmptyValidForAndTheEntityRefOfAnEverythingAction(t *testing.T) {
	p := stored()
	p.ValidFor = domain.TimePeriod{}
	p.Patterns[0].Actions = []domain.Action{{Type: domain.ActionPercentage, Value: "10"}}
	rec := do(serve(&fakeSvc{promotion: p}), writer(), http.MethodPost, handler.BasePath,
		`{"name":"All","pattern":[{"action":[{"actionType":"percentage","actionValue":"10"}]}]}`)

	require.Equal(t, http.StatusCreated, rec.Code)
	assert.NotContains(t, rec.Body.String(), "validFor")
	assert.NotContains(t, rec.Body.String(), "actionEntityRef")
}

func TestCreate_CarriesEveryKindOfRejectedInputToTheUseCase(t *testing.T) {
	svc := &fakeSvc{promotion: stored()}
	rec := do(serve(svc), writer(), http.MethodPost, handler.BasePath, `{"name":"x","pattern":[
	  {"criteriaGroup":[{"criteria":[{"criteriaParameter":"channel"},{"criteriaParameter":"x"}]},{"criteria":[{}]},{}],
	   "validFor":{"startDateTime":"2027-01-01T00:00:00Z"},"action":[]}]}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, 3, svc.gotNew.Patterns[0].Criteria, "the criteria of every group are counted")
	assert.True(t, svc.gotNew.Patterns[0].HasValidFor)
}

func TestCreate_EntityRefProblemsAre422WithThePathOfTheField(t *testing.T) {
	for name, ref := range map[string]string{
		"no id":        `{"@referredType":"ProductOffering"}`,
		"another type": `{"id":"` + offering + `","@referredType":"Product"}`,
	} {
		svc := &fakeSvc{}
		rec := do(serve(svc), writer(), http.MethodPost, handler.BasePath,
			`{"name":"x","pattern":[{"action":[{"actionType":"percentage","actionValue":"5","actionEntityRef":`+ref+`}]}]}`)
		assert.Equal(t, http.StatusUnprocessableEntity, rec.Code, name)
		assert.Contains(t, rec.Body.String(), "pattern[0].action[0].actionEntityRef", name)
		assert.Empty(t, svc.called)
	}
}

func TestCreate_DomainValidationIs422(t *testing.T) {
	svc := &fakeSvc{err: &domain.ValidationError{Message: "promotionType must be Discount"}}
	rec := do(serve(svc), writer(), http.MethodPost, handler.BasePath, createBody)
	require.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.JSONEq(t, `{"code":"invalidBody","reason":"Unprocessable Entity","message":"promotionType must be Discount","status":"422"}`, rec.Body.String())
}

func TestCreate_MalformedBodiesAre400(t *testing.T) {
	for name, body := range map[string]string{
		"not json":      `{"name":`,
		"wrong type":    `{"name":5}`,
		"bad date":      `{"name":"x","validFor":{"startDateTime":"yesterday"}}`,
		"two documents": createBody + createBody,
		"number value":  `{"name":"x","pattern":[{"action":[{"actionType":"percentage","actionValue":15}]}]}`,
	} {
		svc := &fakeSvc{}
		rec := do(serve(svc), writer(), http.MethodPost, handler.BasePath, body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, name)
		assert.Empty(t, svc.called, name)
	}
}

func TestCreate_BodyOverOneMiBIs413(t *testing.T) {
	big := `{"name":"` + strings.Repeat("a", 1<<20) + `"}`
	rec := do(serve(&fakeSvc{}), writer(), http.MethodPost, handler.BasePath, big)
	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
}

// ---- get, list ----

func TestGet_ReturnsThePromotionOr404(t *testing.T) {
	svc := &fakeSvc{promotion: stored()}
	rec := do(serve(svc), reader(), http.MethodGet, handler.BasePath+"/p-1", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "p-1", svc.gotID)
	var body struct {
		ID, Href string
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, "p-1", body.ID)
	assert.Equal(t, handler.BasePath+"/p-1", body.Href)

	rec = do(serve(&fakeSvc{err: domain.ErrNotFound}), reader(), http.MethodGet, handler.BasePath+"/nope", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestList_PagesFiltersAndCounts(t *testing.T) {
	svc := &fakeSvc{list: []*domain.Promotion{stored(), stored()}, total: 9}
	rec := do(serve(svc), reader(), http.MethodGet, handler.BasePath+"?lifecycleStatus=release&offset=4&limit=2", "")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, ports.ListFilter{LifecycleStatus: "release", Offset: 4, Limit: 2}, svc.gotList)
	assert.Equal(t, "9", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, "2", rec.Header().Get("X-Result-Count"))
	var out []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	assert.Len(t, out, 2)

	svc = &fakeSvc{}
	rec = do(serve(svc), reader(), http.MethodGet, handler.BasePath, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, ports.ListFilter{Limit: 100}, svc.gotList, "no filter, default page")
	assert.JSONEq(t, `[]`, rec.Body.String())
}

func TestList_BadQueryIs400(t *testing.T) {
	for _, q := range []string{"?offset=-1", "?offset=x", "?limit=0", "?limit=501", "?limit=x", "?lifecycleStatus=", "?lifecycleStatus=Released"} {
		svc := &fakeSvc{}
		rec := do(serve(svc), reader(), http.MethodGet, handler.BasePath+q, "")
		assert.Equal(t, http.StatusBadRequest, rec.Code, q)
		assert.Empty(t, svc.called, q)
	}
	rec := do(serve(&fakeSvc{}), reader(), http.MethodGet, handler.BasePath+"?limit=500&offset=0", "")
	assert.Equal(t, http.StatusOK, rec.Code)
}

// ---- patch ----

func TestPatch_IsAMergePatch(t *testing.T) {
	svc := &fakeSvc{promotion: stored()}
	rec := do(serve(svc), writer(), http.MethodPatch, handler.BasePath+"/p-1", `{"name":"New","lifecycleStatus":"suspend"}`,
		"Content-Type", "application/merge-patch+json; charset=utf-8")

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "p-1", svc.gotID)
	require.NotNil(t, svc.gotPatch.Name)
	assert.Equal(t, "New", *svc.gotPatch.Name)
	assert.Equal(t, domain.StatusSuspend, *svc.gotPatch.LifecycleStatus)
	assert.Nil(t, svc.gotPatch.Description)
	assert.Nil(t, svc.gotPatch.ValidFor, "an absent validFor is left alone")
	assert.Nil(t, svc.gotPatch.Patterns)
}

func TestPatch_ValidForNullOpensBothEndsAndAnObjectReplacesIt(t *testing.T) {
	svc := &fakeSvc{promotion: stored()}
	rec := do(serve(svc), writer(), http.MethodPatch, handler.BasePath+"/p-1", `{"validFor":null}`, "Content-Type", "application/json")
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, svc.gotPatch.ValidFor)
	assert.Equal(t, domain.TimePeriod{}, *svc.gotPatch.ValidFor)

	rec = do(serve(svc), writer(), http.MethodPatch, handler.BasePath+"/p-1",
		`{"validFor":{"endDateTime":"2027-05-01T00:00:00Z"},"pattern":[{"action":[{"actionType":"percentage","actionValue":"7"}]}]}`,
		"Content-Type", "application/json")
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotNil(t, svc.gotPatch.ValidFor)
	assert.Nil(t, svc.gotPatch.ValidFor.StartDateTime)
	assert.NotNil(t, svc.gotPatch.ValidFor.EndDateTime)
	require.NotNil(t, svc.gotPatch.Patterns)
	assert.Equal(t, "7", (*svc.gotPatch.Patterns)[0].Actions[0].Value)
}

func TestPatch_RefusalsAndFailures(t *testing.T) {
	svc := &fakeSvc{}
	rec := do(serve(svc), writer(), http.MethodPatch, handler.BasePath+"/p-1", `{"name":"x"}`, "Content-Type", "text/plain")
	assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code)
	rec = do(serve(svc), writer(), http.MethodPatch, handler.BasePath+"/p-1", `{"name":"x"}`)
	assert.Equal(t, http.StatusUnsupportedMediaType, rec.Code, "no Content-Type")
	rec = do(serve(svc), writer(), http.MethodPatch, handler.BasePath+"/p-1", `{"name":`, "Content-Type", "application/json")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	rec = do(serve(svc), writer(), http.MethodPatch, handler.BasePath+"/p-1",
		`{"pattern":[{"action":[{"actionType":"percentage","actionValue":"7","actionEntityRef":{}}]}]}`, "Content-Type", "application/json")
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
	assert.Empty(t, svc.called)

	rec = do(serve(&fakeSvc{err: domain.ErrNotFound}), writer(), http.MethodPatch, handler.BasePath+"/p-1", `{}`, "Content-Type", "application/json")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	rec = do(serve(&fakeSvc{err: &domain.ValidationError{Message: "lifecycleStatus cannot change: retirement is terminal"}}),
		writer(), http.MethodPatch, handler.BasePath+"/p-1", `{}`, "Content-Type", "application/json")
	assert.Equal(t, http.StatusUnprocessableEntity, rec.Code)
}

// ---- delete, errors, middleware ----

func TestDelete_Is204Or404(t *testing.T) {
	svc := &fakeSvc{}
	rec := do(serve(svc), writer(), http.MethodDelete, handler.BasePath+"/p-1", "")
	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Empty(t, rec.Body.String())
	assert.Equal(t, "p-1", svc.gotID)

	rec = do(serve(&fakeSvc{err: domain.ErrNotFound}), writer(), http.MethodDelete, handler.BasePath+"/p-1", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestAnUnexpectedErrorIs500WithoutItsCause(t *testing.T) {
	rec := do(serve(&fakeSvc{err: errors.New("connection refused: 10.0.0.7")}), reader(), http.MethodGet, handler.BasePath+"/p-1", "")
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.NotContains(t, rec.Body.String(), "10.0.0.7")
}

func TestAnUnknownPathWithAValidTokenIsAJSON404(t *testing.T) {
	rec := do(serve(&fakeSvc{}), reader(), http.MethodGet, "/nope", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
}

func TestMiddleware_EchoesOrGeneratesTheCorrelationIdAndLogsTheRequest(t *testing.T) {
	var logged bytes.Buffer
	var seen any
	h := handler.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Context().Value(rabbitmq.ContextKeyCorrelationID)
		if r.URL.Path == "/teapot" {
			w.WriteHeader(http.StatusTeapot)
		}
	}), slog.New(slog.NewJSONHandler(&logged, nil)))

	rec := do(h, "", http.MethodGet, "/teapot", "", rabbitmq.HeaderCorrelationID, "corr-1")
	assert.Equal(t, "corr-1", rec.Header().Get(rabbitmq.HeaderCorrelationID))
	assert.Equal(t, "corr-1", seen)
	assert.Contains(t, logged.String(), `"status":418`)
	assert.Contains(t, logged.String(), `"correlation_id":"corr-1"`)

	rec = do(h, "", http.MethodGet, "/other", "")
	assert.NotEmpty(t, rec.Header().Get(rabbitmq.HeaderCorrelationID), "one is generated")

	logged.Reset()
	for _, p := range []string{"/healthz", "/readyz", "/health"} {
		do(h, "", http.MethodGet, p, "")
	}
	assert.Empty(t, logged.String(), "probes are not logged")
}

func TestList_AFailureOfTheUseCaseIs500(t *testing.T) {
	rec := do(serve(&fakeSvc{err: errors.New("db down")}), reader(), http.MethodGet, handler.BasePath, "")
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

// brokenWriter fails every body write, as a client that hung up does.
type brokenWriter struct{ httptest.ResponseRecorder }

func (*brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestAResponseThatCannotBeWrittenIsLoggedNotFatal(t *testing.T) {
	w := &brokenWriter{*httptest.NewRecorder()}
	req := httptest.NewRequest(http.MethodGet, handler.BasePath+"/p-1", nil)
	req.Header.Set("Authorization", "Bearer "+reader())

	assert.NotPanics(t, func() { serve(&fakeSvc{promotion: stored()}).ServeHTTP(w, req) })
	assert.Equal(t, http.StatusOK, w.Code)
}
