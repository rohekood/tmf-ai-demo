package handler_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/apiauth/apiauthtest"
	"tmf/services/billing-invoicing/internal/adapter/handler"
	"tmf/services/billing-invoicing/internal/core/domain"
)

const runBody = `{"billingAccount":{"id":"c1"},"period":"2026-12"}`

type call struct{ method, path, body string }

// every path of the API: the two collections and a record of each, the bill run, an unknown path.
var calls = []call{
	{http.MethodGet, handler.BillPath + "?billingAccount.id=c1", ""},
	{http.MethodGet, handler.BillPath + "/b1", ""},
	{http.MethodGet, handler.CreditNotePath + "?billingAccount.id=c1", ""},
	{http.MethodGet, handler.CreditNotePath + "/cn-1", ""},
	{http.MethodPost, handler.BillRunPath, runBody},
	{http.MethodPost, handler.PaymentAllocationPath, `{"billingAccount":{"id":"c1"}}`},
	{http.MethodGet, "/no/such/path", ""},
	{http.MethodGet, "/", ""},
}

func TestEveryPathRefusesARequestWithoutAValidToken(t *testing.T) {
	good := operatorToken()
	for _, tok := range []string{"", "forged", apiauthtest.Tamper(good)} {
		for _, c := range calls {
			svc := &fakeSvc{}
			rec := doAs(serve(svc), tok, c.method, c.path, c.body)
			assert.Equal(t, http.StatusUnauthorized, rec.Code, "%q %s %s", tok, c.method, c.path)
			assert.Zero(t, svc.calls, "the use case was never called")
		}
	}
}

func TestATokenWithoutTheScopeIsForbiddenBeforeTheRequestIsLookedAt(t *testing.T) {
	for name, tok := range map[string]string{
		"no scope":                   customerToken("c1"),
		"unrelated scope":            customerToken("c1", "order:read"),
		"own read, no customer":      token("someone", handler.ScopeBillRead),
		"operator of something else": token("op", "order:read:any"),
	} {
		for _, c := range calls[:6] {
			// A malformed body, an invalid limit and an empty filter must not matter: the scope
			// is checked first.
			path := c.path
			body := c.body
			if c.method == http.MethodPost {
				body = "{not json"
			} else {
				path += "&limit=zzz&billingAccount.id="
			}
			svc := &fakeSvc{}
			rec := doAs(serve(svc), tok, c.method, path, body)
			require.Equal(t, http.StatusForbidden, rec.Code, "%s: %s %s", name, c.method, c.path)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), "insufficient_scope")
			assert.Zero(t, svc.calls, "the use case was never called")
		}
	}
}

func TestTheBillRunScopeReadsNothing(t *testing.T) {
	for _, c := range calls[:4] {
		svc := &fakeSvc{}
		rec := doAs(serve(svc), token("op", handler.ScopeBillRunCreateAny), c.method, c.path, "")
		assert.Equal(t, http.StatusForbidden, rec.Code, c.path)
		assert.Zero(t, svc.calls)
	}
}

func TestACustomerCannotRunABillRunNorCanAReaderOfEveryAccount(t *testing.T) {
	for _, tok := range []string{
		customerToken("c1", handler.ScopeBillRead, handler.ScopeBillReadAny),
		token("reader", handler.ScopeBillReadAny),
	} {
		svc := &fakeSvc{}
		for _, c := range calls[4:6] {
			rec := doAs(serve(svc), tok, c.method, c.path, c.body)
			assert.Equal(t, http.StatusForbidden, rec.Code, c.path)
			assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `scope="billrun:create:any"`)
			assert.Zero(t, svc.calls)
		}
	}
}

func TestATokenIssuedToACustomerIsRefusedTheBillRunEvenWithTheScope(t *testing.T) {
	tok := customerToken("c1", handler.ScopeBillRunCreateAny, handler.ScopeBillReadAny)
	for _, c := range calls[4:6] {
		svc := &fakeSvc{}
		rec := doAs(serve(svc), tok, c.method, c.path, c.body)
		require.Equal(t, http.StatusForbidden, rec.Code, c.path)
		assert.Contains(t, rec.Header().Get("WWW-Authenticate"), "insufficient_scope")
		assert.Contains(t, rec.Body.String(), "not a token issued to a customer")
		assert.Zero(t, svc.calls, "nothing was billed or allocated")
	}
}

func TestABillRunIsAnOperatorsAndItsAuditUserIsTheTokenSubject(t *testing.T) {
	svc := &fakeSvc{run: domain.BillRunResult{Period: "2026-12", State: domain.RunNothingToBill}}
	rec := doAs(serve(svc), token("auth0|operator", handler.ScopeBillRunCreateAny), http.MethodPost, handler.BillRunPath, runBody)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "auth0|operator", svc.gotUser, "the subject, never the forged X-User-ID")
	assert.Equal(t, "c1", svc.gotAcct)
}

func TestACustomerReadsItsOwnBillsOnly(t *testing.T) {
	own := customerToken("c1", handler.ScopeBillRead)

	// Without the filter it reads its own account; naming it is the same.
	for _, q := range []string{"", "?billingAccount.id=c1"} {
		svc := &fakeSvc{list: []domain.Bill{bill()}}
		rec := doAs(serve(svc), own, http.MethodGet, handler.BillPath+q, "")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, "c1", svc.gotAcct)
	}

	// Another customer's account is refused whether or not it has bills, and so is an empty value.
	svc := &fakeSvc{}
	rec := doAs(serve(svc), own, http.MethodGet, handler.BillPath+"?billingAccount.id=c2", "")
	assert.Equal(t, http.StatusForbidden, rec.Code)
	assert.Contains(t, rec.Header().Get("WWW-Authenticate"), `scope="bill:read:any"`)
	rec = doAs(serve(svc), own, http.MethodGet, handler.BillPath+"?billingAccount.id=", "")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Zero(t, svc.calls)

	// A bill by id: its own is served, another account's is the 404 of an unknown id.
	svc = &fakeSvc{get: bill()}
	assert.Equal(t, http.StatusOK, doAs(serve(svc), own, http.MethodGet, handler.BillPath+"/b1", "").Code)
	foreign := doAs(serve(svc), customerToken("c2", handler.ScopeBillRead), http.MethodGet, handler.BillPath+"/b1", "")
	unknown := doAs(serve(&fakeSvc{err: domain.ErrNotFound}), customerToken("c2", handler.ScopeBillRead), http.MethodGet, handler.BillPath+"/b1", "")
	assert.Equal(t, http.StatusNotFound, foreign.Code)
	assert.Equal(t, unknown.Body.String(), foreign.Body.String(), "a foreign bill looks like an unknown one")
}

func TestACustomerReadsItsOwnCreditNotesOnly(t *testing.T) {
	own := customerToken("c1", handler.ScopeBillRead)

	svc := &fakeSvc{credits: []domain.CreditNote{creditNote()}}
	rec := doAs(serve(svc), own, http.MethodGet, handler.CreditNotePath, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "c1", svc.gotAcct)

	svc = &fakeSvc{}
	assert.Equal(t, http.StatusForbidden, doAs(serve(svc), own, http.MethodGet, handler.CreditNotePath+"?billingAccount.id=c2", "").Code)
	assert.Equal(t, http.StatusBadRequest, doAs(serve(svc), own, http.MethodGet, handler.CreditNotePath+"?billingAccount.id=", "").Code)
	assert.Zero(t, svc.calls)

	svc = &fakeSvc{credit: creditNote()}
	assert.Equal(t, http.StatusOK, doAs(serve(svc), own, http.MethodGet, handler.CreditNotePath+"/cn-1", "").Code)
	assert.Equal(t, http.StatusNotFound, doAs(serve(svc), customerToken("c2", handler.ScopeBillRead), http.MethodGet, handler.CreditNotePath+"/cn-1", "").Code)
}

func TestAnOperatorReadsAnyAccountAndMustNameOne(t *testing.T) {
	op := token("op", handler.ScopeBillReadAny)
	svc := &fakeSvc{list: []domain.Bill{bill()}, get: bill(), credit: creditNote(), credits: []domain.CreditNote{creditNote()}}
	for _, c := range calls[:4] {
		rec := doAs(serve(svc), op, c.method, c.path, "")
		assert.Equal(t, http.StatusOK, rec.Code, c.path)
	}
	assert.Equal(t, "c1", svc.gotAcct)

	// The operator's list filter is passed through as is, the use case refuses a missing one.
	svc = &fakeSvc{err: domain.ErrInvalidRequest}
	rec := doAs(serve(svc), op, http.MethodGet, handler.BillPath, "")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "", svc.gotAcct)

	// A plain read scope with the :any scope held too is an operator: it reads a foreign account.
	both := customerToken("c1", handler.ScopeBillRead, handler.ScopeBillReadAny)
	svc = &fakeSvc{list: []domain.Bill{bill()}}
	assert.Equal(t, http.StatusOK, doAs(serve(svc), both, http.MethodGet, handler.BillPath+"?billingAccount.id=c9", "").Code)
	assert.Equal(t, "c9", svc.gotAcct)
}

func TestAnUnknownPathBehindAValidTokenIsAJSON404(t *testing.T) {
	rec := do(serve(&fakeSvc{}), http.MethodGet, "/no/such/path", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "notFound", decode[map[string]any](t, rec)["code"])
}

// brokenWriter fails every body write, like a client that hung up.
type brokenWriter struct{ header http.Header }

func (b brokenWriter) Header() http.Header     { return b.header }
func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("client gone") }
func (brokenWriter) WriteHeader(int)           {}

func TestAResponseThatCannotBeWrittenIsLoggedNotFatal(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/no/such/path", nil)
	req.Header.Set("Authorization", "Bearer "+operatorToken())
	assert.NotPanics(t, func() { serve(&fakeSvc{}).ServeHTTP(brokenWriter{header: http.Header{}}, req) })
}
