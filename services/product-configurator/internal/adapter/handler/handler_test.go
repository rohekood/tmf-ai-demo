package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/product-configurator/internal/adapter/handler"
	"tmf/services/product-configurator/internal/core/domain"
	"tmf/services/product-configurator/internal/core/ports"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

type fakePolicies struct {
	warnings   []string
	err        error
	policy     domain.Policy
	created    domain.Policy
	patchedID  string
	patch      ports.PolicyPatch
	listStatus string
	offset     int
	limit      int
	deletedID  string
}

func (f *fakePolicies) Create(_ context.Context, p domain.Policy) (domain.Policy, []string, error) {
	f.created = p
	return f.policy, f.warnings, f.err
}

func (f *fakePolicies) Get(context.Context, string) (domain.Policy, error) { return f.policy, f.err }

func (f *fakePolicies) List(_ context.Context, status string, offset, limit int) ([]domain.Policy, error) {
	f.listStatus, f.offset, f.limit = status, offset, limit
	return []domain.Policy{f.policy}, f.err
}

func (f *fakePolicies) Patch(_ context.Context, id string, p ports.PolicyPatch) (domain.Policy, []string, error) {
	f.patchedID, f.patch = id, p
	return f.policy, f.warnings, f.err
}

func (f *fakePolicies) Delete(_ context.Context, id string) error { f.deletedID = id; return f.err }

type fakeConfigurator struct {
	items []domain.Item
	vs    []domain.Violation
	err   error
}

func (f *fakeConfigurator) Check(_ context.Context, items []domain.Item) ([]domain.Violation, error) {
	f.items = items
	return f.vs, f.err
}

var stored = domain.Policy{
	ID: "p-1", Name: "Router needs access", Description: "d", Status: domain.StatusActive, Version: 2, UpdatedAt: t0,
	Rules: []domain.Rule{
		{Type: domain.RuleRequires, Subject: domain.Selector{Offering: "Wifi 6 Router"}, Target: domain.Selector{Category: "Internet"}, Message: "m"},
		{Type: domain.RuleMaxQuantity, Subject: domain.Selector{Category: "Devices"}, Max: 1},
	},
}

const storedJSON = `{"id":"p-1","href":"/tmf-api/policyManagement/v4/policy/p-1","@type":"Policy","name":"Router needs access","description":"d","lifecycleStatus":"Active","version":"2","lastUpdate":"2026-12-01T10:00:00Z","policyRule":[{"ruleType":"requires","subject":{"offering":"Wifi 6 Router"},"target":{"category":"Internet"},"message":"m"},{"ruleType":"maxQuantity","subject":{"category":"Devices"},"max":1}]}`

type env struct {
	srv *httptest.Server
	p   *fakePolicies
	c   *fakeConfigurator
}

func setup(t *testing.T) env {
	t.Helper()
	e := env{p: &fakePolicies{policy: stored}, c: &fakeConfigurator{}}
	mux := http.NewServeMux()
	handler.NewHTTP(e.p, e.c).Register(mux)
	e.srv = httptest.NewServer(mux)
	t.Cleanup(e.srv.Close)
	return e
}

func do(t *testing.T, method, url, body string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp, string(b)
}

func TestGet(t *testing.T) {
	e := setup(t)
	resp, body := do(t, "GET", e.srv.URL+handler.BasePath+"/p-1", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	assert.JSONEq(t, storedJSON, body)
}

func TestIDsThatCannotBePolicyIdsAre404WithoutTouchingTheUseCase(t *testing.T) {
	e := setup(t)
	e.p.err = errors.New("must not be called")
	for _, method := range []string{"GET", "PATCH", "DELETE"} {
		resp, body := do(t, method, e.srv.URL+handler.BasePath+"/"+strings.Repeat("a", 65), `{"name":"x"}`)
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, method)
		assert.Contains(t, body, "policy not found")
	}
	assert.Empty(t, e.p.patchedID)
	assert.Empty(t, e.p.deletedID)
}

func TestList(t *testing.T) {
	e := setup(t)
	resp, body := do(t, "GET", e.srv.URL+handler.BasePath+"?lifecycleStatus=Active&offset=5&limit=7", "")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "1", resp.Header.Get("X-Result-Count"))
	assert.JSONEq(t, "["+storedJSON+"]", body)
	assert.Equal(t, "Active", e.p.listStatus)
	assert.Equal(t, 5, e.p.offset)
	assert.Equal(t, 7, e.p.limit)

	_, _ = do(t, "GET", e.srv.URL+handler.BasePath, "")
	assert.Equal(t, [3]any{"", 0, 100}, [3]any{e.p.listStatus, e.p.offset, e.p.limit}, "defaults")
	_, _ = do(t, "GET", e.srv.URL+handler.BasePath+"?limit=500", "")
	assert.Equal(t, 500, e.p.limit, "the maximum is admitted")
}

func TestListRejectsBadPaging(t *testing.T) {
	e := setup(t)
	for _, q := range []string{"offset=-1", "offset=x", "limit=0", "limit=501", "limit=x"} {
		resp, body := do(t, "GET", e.srv.URL+handler.BasePath+"?"+q, "")
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, q)
		assert.Contains(t, body, "limit between 1 and 500", q)
	}
}

func TestCreate(t *testing.T) {
	e := setup(t)
	body := `{"name":"Router needs access","description":"d","lifecycleStatus":"Active","policyRule":[
	  {"ruleType":"requires","subject":{"offering":"Wifi 6 Router"},"target":{"category":"Internet"},"message":"m"},
	  {"ruleType":"maxQuantity","subject":{"category":"Devices"},"max":1}]}`
	resp, got := do(t, "POST", e.srv.URL+handler.BasePath, body)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	assert.Equal(t, handler.BasePath+"/p-1", resp.Header.Get("Location"))
	assert.JSONEq(t, storedJSON, got)

	want := stored
	want.ID, want.Version, want.UpdatedAt = "", 0, time.Time{}
	assert.Equal(t, want, e.p.created, "the use case gets the policy as the client wrote it")
	assert.Zero(t, e.p.created.Rules[1].Target, "an absent target is the zero selector")
}

func TestCreateFailures(t *testing.T) {
	e := setup(t)
	resp, body := do(t, "POST", e.srv.URL+handler.BasePath, `{not json`)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, body, "not valid JSON")

	e.p.err = errors.New("invalid request: x")
	e.p.err = domain.ErrInvalid
	resp, _ = do(t, "POST", e.srv.URL+handler.BasePath, `{"name":""}`)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	e.p.err = errors.New("db exploded: secret")
	resp, body = do(t, "POST", e.srv.URL+handler.BasePath, `{"name":"x"}`)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.NotContains(t, body, "secret")
}

func TestPatch(t *testing.T) {
	e := setup(t)
	resp, got := do(t, "PATCH", e.srv.URL+handler.BasePath+"/p-1", `{"lifecycleStatus":"Inactive"}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.JSONEq(t, storedJSON, got)
	assert.Equal(t, "p-1", e.p.patchedID)
	require.NotNil(t, e.p.patch.Status)
	assert.Equal(t, "Inactive", *e.p.patch.Status)
	assert.Nil(t, e.p.patch.Name)
	assert.Nil(t, e.p.patch.Description)
	assert.Nil(t, e.p.patch.Rules)

	_, _ = do(t, "PATCH", e.srv.URL+handler.BasePath+"/p-1", `{"name":"n","description":"","policyRule":[{"ruleType":"maxQuantity","subject":{"category":"D"},"max":2}]}`)
	assert.Equal(t, "n", *e.p.patch.Name)
	assert.Equal(t, "", *e.p.patch.Description, "an empty description is a change, not an absent field")
	require.NotNil(t, e.p.patch.Rules)
	assert.Equal(t, []domain.Rule{{Type: domain.RuleMaxQuantity, Subject: domain.Selector{Category: "D"}, Max: 2}}, *e.p.patch.Rules)
}

func TestPatchFailures(t *testing.T) {
	e := setup(t)
	for _, body := range []string{`{nope`, `{}`, `{"unknown":1}`} {
		resp, _ := do(t, "PATCH", e.srv.URL+handler.BasePath+"/p-1", body)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, body)
	}
	assert.Empty(t, e.p.patchedID)

	e.p.err = domain.ErrNotFound
	resp, _ := do(t, "PATCH", e.srv.URL+handler.BasePath+"/p-1", `{"name":"n"}`)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestDelete(t *testing.T) {
	e := setup(t)
	resp, body := do(t, "DELETE", e.srv.URL+handler.BasePath+"/p-1", "")
	assert.Equal(t, http.StatusNoContent, resp.StatusCode)
	assert.Empty(t, body)
	assert.Equal(t, "p-1", e.p.deletedID)

	e.p.err = domain.ErrNotFound
	resp, _ = do(t, "DELETE", e.srv.URL+handler.BasePath+"/p-1", "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestGetAndListFailures(t *testing.T) {
	e := setup(t)
	e.p.err = domain.ErrNotFound
	resp, _ := do(t, "GET", e.srv.URL+handler.BasePath+"/p-1", "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	e.p.err = domain.ErrInvalid
	resp, _ = do(t, "GET", e.srv.URL+handler.BasePath+"?lifecycleStatus=x", "")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

func TestCheck_ValidAndInvalid(t *testing.T) {
	e := setup(t)
	url := e.srv.URL + handler.CheckPath
	resp, body := do(t, "POST", url, `{"configurationItem":[{"productOffering":{"id":"a"},"quantity":2},{"productOffering":{"id":"b"}}]}`)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.JSONEq(t, `{"@type":"CheckProductConfiguration","state":"valid","violation":[]}`, body)
	assert.Equal(t, []domain.Item{{OfferingID: "a", Quantity: 2}, {OfferingID: "b", Quantity: 1}}, e.c.items, "quantity defaults to 1")

	e.c.vs = []domain.Violation{
		{Code: domain.CodeDependencyMissing, PolicyID: "p-1", RuleIndex: 1, Message: "needs a line", Offerings: []string{"router"}},
		{Code: domain.CodeOfferingUnknown, Message: "ghost", Offerings: []string{"ghost"}},
	}
	resp, body = do(t, "POST", url, `{"configurationItem":[{"productOffering":{"id":"router"}}]}`)
	require.Equal(t, http.StatusOK, resp.StatusCode, "the verdict is the resource: an invalid configuration is still a 200")
	assert.JSONEq(t, `{"@type":"CheckProductConfiguration","state":"invalid","violation":[
	  {"@type":"ConfigurationViolation","code":"DEPENDENCY_MISSING","message":"needs a line","policy":{"id":"p-1","href":"/tmf-api/policyManagement/v4/policy/p-1","ruleIndex":1},"productOffering":[{"id":"router"}]},
	  {"@type":"ConfigurationViolation","code":"OFFERING_UNKNOWN","message":"ghost","productOffering":[{"id":"ghost"}]}]}`, body)
}

func TestCheck_Failures(t *testing.T) {
	e := setup(t)
	url := e.srv.URL + handler.CheckPath
	resp, _ := do(t, "POST", url, `[`)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	e.c.err = domain.ErrInvalid
	resp, _ = do(t, "POST", url, `{}`)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	e.c.err = errors.Join(domain.ErrDependency, errors.New("query.catalog.offering.list: secret"))
	resp, body := do(t, "POST", url, `{"configurationItem":[{"productOffering":{"id":"a"}}]}`)
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	assert.NotContains(t, body, "secret")
	assert.Contains(t, body, "catalog is unavailable")

	var apiErr map[string]string
	require.NoError(t, json.Unmarshal([]byte(body), &apiErr))
	assert.Equal(t, "502", apiErr["code"])
	assert.Equal(t, "Bad Gateway", apiErr["reason"])
}

func TestBodyIsBounded(t *testing.T) {
	e := setup(t)
	big := `{"name":"` + strings.Repeat("a", 2<<20) + `"}`
	resp, _ := do(t, "POST", e.srv.URL+handler.BasePath, big)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
}

// brokenWriter fails every body write, like a client that hung up.
type brokenWriter struct{ header http.Header }

func (b *brokenWriter) Header() http.Header       { return b.header }
func (b *brokenWriter) WriteHeader(int)           {}
func (b *brokenWriter) Write([]byte) (int, error) { return 0, errors.New("client gone") }

func TestAResponseThatCannotBeWrittenDoesNotPanic(t *testing.T) {
	mux := http.NewServeMux()
	handler.NewHTTP(&fakePolicies{policy: stored}, &fakeConfigurator{}).Register(mux)
	req := httptest.NewRequest("GET", handler.BasePath+"/p-1", nil)
	assert.NotPanics(t, func() { mux.ServeHTTP(&brokenWriter{header: http.Header{}}, req) })
}

func TestCreateAndPatchReturnWarnings(t *testing.T) {
	e := setup(t)
	e.p.warnings = []string{"policyRule[0].target: the catalog has no offering \"x\""}
	for _, method := range []string{"POST", "PATCH"} {
		url := e.srv.URL + handler.BasePath
		body := `{"name":"n","policyRule":[{"ruleType":"maxQuantity","subject":{"category":"D"},"max":2}]}`
		if method == "PATCH" {
			url += "/p-1"
		}
		_, got := do(t, method, url, body)
		assert.Contains(t, got, `"warning":["policyRule[0].target: the catalog has no offering \"x\""]`, method)
	}
	_, got := do(t, "GET", e.srv.URL+handler.BasePath+"/p-1", "")
	assert.NotContains(t, got, "warning", "a read carries no warnings")
}
