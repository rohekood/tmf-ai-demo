package handler_test

import (
	"context"
	"encoding/json"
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
	"tmf/pkg/apiauth/apiauthtest"
	"tmf/services/credit-check/internal/adapter/handler"
	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
)

// fakeAdmin is the admin use case: it records the calls and answers what is set.
type fakeAdmin struct {
	grants   []ports.ExemptionGrant
	actor    string
	revoked  string
	listed   []ports.ExemptionQuery
	result   domain.Exemption
	list     []domain.Exemption
	total    int
	err      error
	clockNow time.Time
}

func (f *fakeAdmin) Grant(_ context.Context, actor string, g ports.ExemptionGrant) (domain.Exemption, error) {
	f.actor = actor
	f.grants = append(f.grants, g)
	return f.result, f.err
}
func (f *fakeAdmin) Revoke(_ context.Context, actor, id string) (domain.Exemption, error) {
	f.actor, f.revoked = actor, id
	return f.result, f.err
}
func (f *fakeAdmin) List(_ context.Context, q ports.ExemptionQuery) ([]domain.Exemption, int, error) {
	f.listed = append(f.listed, q)
	return f.list, f.total, f.err
}
func (f *fakeAdmin) Now() time.Time { return f.clockNow }

type adminEnv struct {
	srv    *httptest.Server
	issuer *apiauthtest.Issuer
	uc     *fakeAdmin
}

func newAdminEnv(t *testing.T) *adminEnv {
	t.Helper()
	issuer := apiauthtest.New(t)
	auth, err := apiauth.New(issuer.Config())
	require.NoError(t, err)
	uc := &fakeAdmin{clockNow: testNow}
	srv := httptest.NewServer(handler.NewExemptionHandler(uc, auth, slog.New(slog.DiscardHandler)).Handler())
	t.Cleanup(srv.Close)
	return &adminEnv{srv: srv, issuer: issuer, uc: uc}
}

func (e *adminEnv) do(t *testing.T, method, path, body string, claims *apiauthtest.Claims) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	require.NoError(t, err)
	if claims != nil {
		req.Header.Set("Authorization", "Bearer "+e.issuer.Token(*claims))
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

var adminClaims = apiauthtest.Claims{Sub: "op-1", Scopes: []string{handler.ScopeExemptionAdmin}}

func TestExemptionAPI_RequiresATokenWithTheAdminScope(t *testing.T) {
	e := newAdminEnv(t)
	for name, c := range map[string]struct {
		claims *apiauthtest.Claims
		want   int
	}{
		"no token":        {nil, http.StatusUnauthorized},
		"bad signature":   {&apiauthtest.Claims{Sub: "op", Scopes: []string{handler.ScopeExemptionAdmin}, BadSignature: true}, http.StatusUnauthorized},
		"no scope":        {&apiauthtest.Claims{Sub: "user-1", Customer: "c-1"}, http.StatusForbidden},
		"another scope":   {&apiauthtest.Claims{Sub: "svc", Scopes: []string{"product:read:any", "order:read:any"}}, http.StatusForbidden},
		"the plain scope": {&apiauthtest.Claims{Sub: "svc", Scopes: []string{"credit-exemption:manage"}}, http.StatusForbidden},
	} {
		for _, route := range []struct{ method, path string }{
			{"GET", handler.ExemptionsPath}, {"POST", handler.ExemptionsPath}, {"POST", handler.ExemptionsPath + "/x/revoke"}, {"GET", "/credit-check-api/other"},
		} {
			t.Run(name+" "+route.method+" "+route.path, func(t *testing.T) {
				e.uc.err = domain.ErrExemptionNotFound
				resp, _ := e.do(t, route.method, route.path, `{}`, c.claims)
				assert.Equal(t, c.want, resp.StatusCode)
				if c.want == http.StatusForbidden {
					assert.Contains(t, resp.Header.Get("WWW-Authenticate"), `error="insufficient_scope"`)
					assert.Contains(t, resp.Header.Get("WWW-Authenticate"), handler.ScopeExemptionAdmin)
				}
			})
		}
	}
	assert.Empty(t, e.uc.grants, "a refused request reaches no use case")
	assert.Empty(t, e.uc.listed)
}

// The scope name is part of the contract with the identity provider (API_AUTH.md): pinned literally.
func TestExemptionAPI_ScopeNameIsPinned(t *testing.T) {
	assert.Equal(t, "credit-exemption:manage:any", handler.ScopeExemptionAdmin)
	assert.Equal(t, "/credit-check-api/v1/exemptions", handler.ExemptionsPath)
}

// The scope may come in the Auth0 permissions array as well as the scope string.
func TestExemptionAPI_AcceptsTheScopeAsAPermission(t *testing.T) {
	e := newAdminEnv(t)
	resp, _ := e.do(t, "GET", handler.ExemptionsPath, "", &apiauthtest.Claims{Sub: "op", Permissions: []string{handler.ScopeExemptionAdmin}})
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func sampleExemption() domain.Exemption {
	until := testNow.Add(24 * time.Hour)
	return domain.Exemption{ID: "id-1", CustomerID: "c-1", Currency: "EUR", Reason: "VIP", GrantedBy: "op-1",
		ValidFrom: testNow.Add(-time.Hour), ValidUntil: &until, CreatedAt: testNow.Add(-time.Hour)}
}

func TestExemptionAPI_GrantCreatesAndReturns201(t *testing.T) {
	e := newAdminEnv(t)
	e.uc.result = sampleExemption()

	resp, body := e.do(t, "POST", handler.ExemptionsPath,
		`{"customerId":"c-1","currency":"EUR","reason":"VIP","validFrom":"2026-12-24T11:00:00Z","validUntil":"2026-12-25T12:00:00Z"}`, &adminClaims)

	require.Equal(t, http.StatusCreated, resp.StatusCode, body)
	assert.Equal(t, handler.ExemptionsPath+"/id-1", resp.Header.Get("Location"))
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	var got map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	assert.Equal(t, "id-1", got["id"])
	assert.Equal(t, "active", got["status"])
	assert.Equal(t, "EUR", got["currency"])
	assert.Equal(t, "op-1", got["grantedBy"])
	assert.NotContains(t, got, "revokedAt")
	require.Len(t, e.uc.grants, 1)
	assert.Equal(t, "op-1", e.uc.actor, "the grantor is the token's subject")
	g := e.uc.grants[0]
	assert.Equal(t, "c-1", g.CustomerID)
	assert.Equal(t, "VIP", g.Reason)
	assert.True(t, g.ValidFrom.Equal(time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)))
	require.NotNil(t, g.ValidUntil)
}

func TestExemptionAPI_GrantRefusesABadBody(t *testing.T) {
	e := newAdminEnv(t)
	for name, body := range map[string]string{
		"not json":       `nope`,
		"unknown field":  `{"customerId":"c-1","reason":"x","grantedBy":"someone else"}`,
		"bad time":       `{"customerId":"c-1","reason":"x","validFrom":"yesterday"}`,
		"wrong type":     `{"customerId":5}`,
		"empty body":     ``,
		"trailing value": `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			resp, out := e.do(t, "POST", handler.ExemptionsPath, body, &adminClaims)
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode, out)
			assert.Contains(t, out, `"code":"badRequest"`)
		})
	}
	assert.Empty(t, e.uc.grants)
}

func TestExemptionAPI_GrantAnswersAValidationFailureWithItsReason(t *testing.T) {
	e := newAdminEnv(t)
	e.uc.err = wrap("reason is required")
	resp, body := e.do(t, "POST", handler.ExemptionsPath, `{"customerId":"c-1"}`, &adminClaims)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.JSONEq(t, `{"code":"badRequest","reason":"reason is required"}`, body)
}

// An erased customer cannot be exempted again (PERSONAL_DATA.md 4.5): 409, the id not echoed.
func TestExemptionAPI_GrantRefusesAnErasedCustomerWith409(t *testing.T) {
	e := newAdminEnv(t)
	e.uc.err = fmt.Errorf("store credit exemption: %w", domain.ErrCustomerErased)
	resp, body := e.do(t, "POST", handler.ExemptionsPath, `{"customerId":"c-1","reason":"x"}`, &adminClaims)
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.JSONEq(t, `{"code":"conflict","reason":"the customer has been erased: no exemption can be granted"}`, body)
}

func wrap(reason string) error { return &invalid{reason} }

type invalid struct{ reason string }

func (i *invalid) Error() string      { return domain.ErrInvalidExemption.Error() + ": " + i.reason }
func (*invalid) Is(target error) bool { return target == domain.ErrInvalidExemption }

func TestExemptionAPI_GrantAnswers500WithoutDetailWhenTheStoreFails(t *testing.T) {
	e := newAdminEnv(t)
	e.uc.err = errors.New("pq: password authentication failed")
	resp, body := e.do(t, "POST", handler.ExemptionsPath, `{"customerId":"c-1","reason":"x"}`, &adminClaims)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.NotContains(t, body, "password")
	assert.Contains(t, body, `"code":"internal"`)
}

func TestExemptionAPI_ListShowsStatusesAndFiltersByCustomer(t *testing.T) {
	e := newAdminEnv(t)
	revoked := testNow.Add(-time.Minute)
	expired := sampleExemption()
	until := testNow.Add(-time.Second)
	expired.ID, expired.ValidUntil = "id-2", &until
	gone := sampleExemption()
	gone.ID, gone.RevokedAt, gone.RevokedBy = "id-3", &revoked, "op-2"
	e.uc.list = []domain.Exemption{sampleExemption(), expired, gone}
	e.uc.total = 7

	resp, body := e.do(t, "GET", handler.ExemptionsPath+"?customerId=c-1", "", &adminClaims)

	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	var got []map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &got))
	require.Len(t, got, 3)
	assert.Equal(t, []any{"active", "expired", "revoked"}, []any{got[0]["status"], got[1]["status"], got[2]["status"]})
	assert.Equal(t, "op-2", got[2]["revokedBy"])
	assert.Equal(t, []ports.ExemptionQuery{{CustomerID: "c-1"}}, e.uc.listed)
	assert.Equal(t, "7", resp.Header.Get("X-Total-Count"), "the total is every match, not the page")
	assert.Equal(t, "3", resp.Header.Get("X-Result-Count"), "the result count is the page size")
}

func TestExemptionAPI_ListReadsTheStatusAndThePage(t *testing.T) {
	e := newAdminEnv(t)
	resp, body := e.do(t, "GET", handler.ExemptionsPath+"?customerId=c-1&status=revoked&limit=20&offset=40", "", &adminClaims)
	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.Equal(t, []ports.ExemptionQuery{{CustomerID: "c-1", Status: domain.ExemptionRevoked, Limit: 20, Offset: 40}}, e.uc.listed)
	assert.Equal(t, "0", resp.Header.Get("X-Result-Count"), "a page beyond the data is empty")
}

func TestExemptionAPI_ListRefusesAnInvalidQuery(t *testing.T) {
	e := newAdminEnv(t)
	for _, q := range []string{"limit=ten", "offset=1.5", "limit=0", "limit=-1"} {
		resp, body := e.do(t, "GET", handler.ExemptionsPath+"?"+q, "", &adminClaims)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, q)
		assert.Contains(t, body, `"code":"badRequest"`)
	}
	assert.Empty(t, e.uc.listed, "a malformed number never reaches the use case")

	e.uc.err = fmt.Errorf("%w: unknown status %q", domain.ErrInvalidExemption, "x")
	resp, body := e.do(t, "GET", handler.ExemptionsPath+"?status=x", "", &adminClaims)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, body, "unknown status")
}

func TestExemptionAPI_ListOfNothingIsAnEmptyArray(t *testing.T) {
	e := newAdminEnv(t)
	resp, body := e.do(t, "GET", handler.ExemptionsPath, "", &adminClaims)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.JSONEq(t, `[]`, body)
	assert.Equal(t, "0", resp.Header.Get("X-Total-Count"))
	assert.Equal(t, "0", resp.Header.Get("X-Result-Count"))
	assert.Equal(t, []ports.ExemptionQuery{{}}, e.uc.listed)

	e.uc.err = errors.New("db down")
	resp, _ = e.do(t, "GET", handler.ExemptionsPath, "", &adminClaims)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

func TestExemptionAPI_Revoke(t *testing.T) {
	e := newAdminEnv(t)
	revoked := testNow
	got := sampleExemption()
	got.RevokedAt, got.RevokedBy = &revoked, "op-1"
	e.uc.result = got

	resp, body := e.do(t, "POST", handler.ExemptionsPath+"/id-1/revoke", "", &adminClaims)

	require.Equal(t, http.StatusOK, resp.StatusCode, body)
	assert.Contains(t, body, `"status":"revoked"`)
	assert.Equal(t, "id-1", e.uc.revoked)
	assert.Equal(t, "op-1", e.uc.actor)

	e.uc.err = domain.ErrExemptionNotFound
	resp, body = e.do(t, "POST", handler.ExemptionsPath+"/nope/revoke", "", &adminClaims)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Contains(t, body, `"code":"notFound"`)

	e.uc.err = errors.New("db down")
	resp, _ = e.do(t, "POST", handler.ExemptionsPath+"/id-1/revoke", "", &adminClaims)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

func TestExemptionAPI_UnknownPathsAndMethodsAreRefused(t *testing.T) {
	e := newAdminEnv(t)
	resp, body := e.do(t, "GET", "/credit-check-api/v1/nothing", "", &adminClaims)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.Contains(t, body, `"code":"notFound"`)
	resp, _ = e.do(t, "DELETE", handler.ExemptionsPath, "", &adminClaims)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "only the three routes exist")
}

type failingWriter struct{ header http.Header }

func (f failingWriter) Header() http.Header     { return f.header }
func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("client gone") }
func (failingWriter) WriteHeader(int)           {}

// A response that cannot be written is logged, not a panic.
func TestExemptionAPI_ALostClientDoesNotPanic(t *testing.T) {
	issuer := apiauthtest.New(t)
	auth, err := apiauth.New(issuer.Config())
	require.NoError(t, err)
	h := handler.NewExemptionHandler(&fakeAdmin{clockNow: testNow}, auth, slog.New(slog.DiscardHandler)).Handler()
	req := httptest.NewRequest("GET", handler.ExemptionsPath, nil)
	req.Header.Set("Authorization", "Bearer "+issuer.Token(adminClaims))
	assert.NotPanics(t, func() { h.ServeHTTP(failingWriter{http.Header{}}, req) })
}
