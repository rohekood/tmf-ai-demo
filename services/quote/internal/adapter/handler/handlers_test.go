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

	"tmf/pkg/rabbitmq"
	"tmf/services/quote/internal/adapter/handler"
	"tmf/services/quote/internal/core/domain"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

type fakeUC struct {
	carts    []domain.PricedCart
	updated  map[string]int
	err      error
	quote    domain.Quote
	quotes   []domain.Quote
	cartID   string
	customer string
	offset   int
	limit    int
	listErr  error
	now      time.Time
}

func (f *fakeUC) CartPriced(_ context.Context, c domain.PricedCart) error {
	f.carts = append(f.carts, c)
	return f.err
}

func (f *fakeUC) CartUpdated(_ context.Context, cartID string, version int) error {
	if f.updated == nil {
		f.updated = map[string]int{}
	}
	f.updated[cartID] = version
	return f.err
}

func (f *fakeUC) CreateQuote(_ context.Context, cartID string) (domain.Quote, error) {
	f.cartID = cartID
	return f.quote, f.err
}

func (f *fakeUC) GetQuote(context.Context, string) (domain.Quote, error) { return f.quote, f.err }

func (f *fakeUC) ListQuotes(_ context.Context, customer string, offset, limit int) ([]domain.Quote, error) {
	f.customer, f.offset, f.limit = customer, offset, limit
	return f.quotes, f.listErr
}

func (f *fakeUC) AcceptQuote(context.Context, string) (domain.Quote, error) { return f.quote, f.err }
func (f *fakeUC) RejectQuote(context.Context, string) (domain.Quote, error) {
	f.quote.State = domain.StateRejected
	return f.quote, f.err
}
func (f *fakeUC) CancelQuote(context.Context, string) (domain.Quote, error) {
	f.quote.State = domain.StateCancelled
	return f.quote, f.err
}
func (f *fakeUC) Now() time.Time { return f.now }

func TestHandleCartPriced_PassesTheCartToTheUseCase(t *testing.T) {
	uc := &fakeUC{}

	require.NoError(t, handler.NewEventHandler(uc).HandleCartPriced(context.Background(),
		[]byte(`{"id":"c1","customerId":"u1","version":2,"items":[]}`)))

	assert.Equal(t, []domain.PricedCart{{CartID: "c1", CustomerID: "u1", Version: 2, Items: []domain.Item{}}}, uc.carts)
}

func TestHandleCartPriced_ErrorClassification(t *testing.T) {
	err := handler.NewEventHandler(&fakeUC{}).HandleCartPriced(context.Background(), []byte("{"))
	require.Error(t, err)
	assert.ErrorIs(t, err, rabbitmq.ErrPermanent, "an unreadable payload is dead-lettered")

	err = handler.NewEventHandler(&fakeUC{err: errors.New("db down")}).HandleCartPriced(context.Background(), []byte(`{"id":"c"}`))
	require.Error(t, err)
	assert.NotErrorIs(t, err, rabbitmq.ErrPermanent, "a transient failure is retried")
}

func TestHandleCartUpdated_PassesTheVersionToTheUseCase(t *testing.T) {
	uc := &fakeUC{}

	require.NoError(t, handler.NewEventHandler(uc).HandleCartUpdated(context.Background(),
		[]byte(`{"id":"c1","version":4,"items":[]}`)))

	assert.Equal(t, map[string]int{"c1": 4}, uc.updated)
}

func TestHandleCartUpdated_ErrorClassification(t *testing.T) {
	err := handler.NewEventHandler(&fakeUC{}).HandleCartUpdated(context.Background(), []byte(`{"version":1}`))
	require.Error(t, err)
	assert.ErrorIs(t, err, rabbitmq.ErrPermanent, "a payload without a cart id is dead-lettered")

	err = handler.NewEventHandler(&fakeUC{err: errors.New("db down")}).HandleCartUpdated(context.Background(), []byte(`{"id":"c"}`))
	require.Error(t, err)
	assert.NotErrorIs(t, err, rabbitmq.ErrPermanent, "a transient failure is retried")
}

func do(t *testing.T, h http.Handler, method, path, body string) (*http.Response, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	out, err := io.ReadAll(rec.Result().Body)
	require.NoError(t, err)
	return rec.Result(), string(out)
}

func sampleQuote() domain.Quote {
	accepted := t0.Add(time.Hour)
	return domain.Quote{
		ID: "q1", CartID: "c1", CartVersion: 3, CustomerID: "u1", State: domain.StateAccepted,
		Items:     []domain.Item{{ID: "i1", OfferingID: "off", Quantity: 2, UnitAmount: 15.99, Currency: "EUR"}},
		Totals:    domain.Totals{Net: 31.98, Tax: 7.68, Gross: 39.66, TaxRate: 0.24, Currency: "EUR"},
		CreatedAt: t0, ValidUntil: t0.Add(24 * time.Hour), AcceptedAt: &accepted,
	}
}

const sampleJSON = `{"id":"q1","href":"/tmf-api/quoteManagement/v4/quote/q1","state":"accepted","quoteDate":"2026-12-01T10:00:00Z",
	"validFor":{"startDateTime":"2026-12-01T10:00:00Z","endDateTime":"2026-12-02T10:00:00Z"},
	"effectiveQuoteCompletionDate":"2026-12-01T11:00:00Z","cartId":"c1","cartVersion":3,
	"relatedParty":[{"id":"u1","role":"customer"}],
	"quoteItem":[{"id":"i1","action":"add","quantity":2,"productOffering":{"id":"off"},
		"quoteItemPrice":[{"priceType":"unitPrice","price":{"dutyFreeAmount":{"unit":"EUR","value":15.99}}}]}],
	"quoteTotalPrice":[{"priceType":"total","price":{"dutyFreeAmount":{"unit":"EUR","value":31.98},
		"taxIncludedAmount":{"unit":"EUR","value":39.66},"taxRate":0.24}}],"@type":"Quote"}`

func TestRest_GetQuoteIsTMF648(t *testing.T) {
	uc := &fakeUC{quote: sampleQuote(), now: t0.Add(2 * time.Hour)}

	resp, body := do(t, handler.NewRestHandler(uc).Handler(), http.MethodGet, handler.BasePath+"/q1", "")

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	assert.JSONEq(t, sampleJSON, body)
}

func TestRest_AnExpiredQuoteIsReportedCancelled(t *testing.T) {
	q := sampleQuote()
	q.State, q.AcceptedAt, q.CustomerID = domain.StateApproved, nil, ""
	uc := &fakeUC{quote: q, now: t0.Add(48 * time.Hour)}

	_, body := do(t, handler.NewRestHandler(uc).Handler(), http.MethodGet, handler.BasePath+"/q1", "")

	assert.Contains(t, body, `"state":"cancelled"`)
	assert.NotContains(t, body, "relatedParty")
	assert.NotContains(t, body, "effectiveQuoteCompletionDate")
}

func TestRest_CreateQuote(t *testing.T) {
	uc := &fakeUC{quote: sampleQuote(), now: t0}

	resp, body := do(t, handler.NewRestHandler(uc).Handler(), http.MethodPost, handler.BasePath, `{"cartId":"c1"}`)

	assert.Equal(t, http.StatusCreated, resp.StatusCode)
	assert.Equal(t, handler.BasePath+"/q1", resp.Header.Get("Location"))
	assert.Equal(t, "c1", uc.cartID)
	assert.Contains(t, body, `"id":"q1"`)
}

func TestRest_CreateQuoteFailures(t *testing.T) {
	h := func(err error) http.Handler { return handler.NewRestHandler(&fakeUC{err: err}).Handler() }

	resp, _ := do(t, h(nil), http.MethodPost, handler.BasePath, "{")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	resp, body := do(t, h(domain.ErrInvalidRequest), http.MethodPost, handler.BasePath, `{}`)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.JSONEq(t, `{"code":"badRequest","reason":"cartId is required"}`, body)

	resp, body = do(t, h(domain.ErrCartNotPriced), http.MethodPost, handler.BasePath, `{"cartId":"c"}`)
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Contains(t, body, "cartNotPriced")

	resp, body = do(t, h(domain.ErrCartPricingPending), http.MethodPost, handler.BasePath, `{"cartId":"c"}`)
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Contains(t, body, "cartPricingPending")

	resp, body = do(t, h(errors.New("db password leaked")), http.MethodPost, handler.BasePath, `{"cartId":"c"}`)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.NotContains(t, body, "leaked")
}

func TestRest_AcceptQuote(t *testing.T) {
	uc := &fakeUC{quote: sampleQuote(), now: t0}

	resp, body := do(t, handler.NewRestHandler(uc).Handler(), http.MethodPatch, handler.BasePath+"/q1", `{"state":"accepted"}`)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, `"state":"accepted"`)
}

func TestRest_RejectAndCancelQuote(t *testing.T) {
	for _, state := range []string{"rejected", "cancelled"} {
		uc := &fakeUC{quote: sampleQuote(), now: t0}

		resp, body := do(t, handler.NewRestHandler(uc).Handler(), http.MethodPatch, handler.BasePath+"/q1", `{"state":"`+state+`"}`)

		assert.Equal(t, http.StatusOK, resp.StatusCode, state)
		assert.Contains(t, body, `"state":"`+state+`"`)
	}
}

func TestRest_TransitionFailures(t *testing.T) {
	for _, state := range []string{"accepted", "rejected", "cancelled"} {
		h := handler.NewRestHandler(&fakeUC{err: domain.ErrInvalidTransition}).Handler()
		resp, body := do(t, h, http.MethodPatch, handler.BasePath+"/q1", `{"state":"`+state+`"}`)
		assert.Equal(t, http.StatusConflict, resp.StatusCode, state)
		assert.Contains(t, body, "invalidTransition")

		h = handler.NewRestHandler(&fakeUC{err: domain.ErrNotFound}).Handler()
		resp, _ = do(t, h, http.MethodPatch, handler.BasePath+"/q1", `{"state":"`+state+`"}`)
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, state)
	}
}

func TestRest_AcceptQuoteFailures(t *testing.T) {
	h := func(err error) http.Handler { return handler.NewRestHandler(&fakeUC{err: err}).Handler() }
	path := handler.BasePath + "/q1"

	for _, body := range []string{"{", `{}`, `{"state":"approved"}`, `{"state":"pendingApproval"}`} {
		resp, _ := do(t, h(nil), http.MethodPatch, path, body)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, body)
	}

	resp, body := do(t, h(domain.ErrQuoteExpired), http.MethodPatch, path, `{"state":"accepted"}`)
	assert.Equal(t, http.StatusConflict, resp.StatusCode)
	assert.Contains(t, body, "quoteExpired")

	resp, _ = do(t, h(domain.ErrNotFound), http.MethodPatch, path, `{"state":"accepted"}`)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
}

func TestRest_GetQuoteNotFound(t *testing.T) {
	resp, body := do(t, handler.NewRestHandler(&fakeUC{err: domain.ErrNotFound}).Handler(), http.MethodGet, handler.BasePath+"/q1", "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.JSONEq(t, `{"code":"notFound","reason":"quote not found"}`, body)
}

func TestRest_ListQuotesPagesFiltersAndCounts(t *testing.T) {
	uc := &fakeUC{quotes: []domain.Quote{{ID: "a"}, {ID: "b"}}, now: t0}
	h := handler.NewRestHandler(uc).Handler()

	resp, body := do(t, h, http.MethodGet, handler.BasePath, "")
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "2", resp.Header.Get("X-Result-Count"))
	assert.Contains(t, body, `"id":"a"`)
	assert.Equal(t, "", uc.customer)
	assert.Equal(t, 0, uc.offset)
	assert.Equal(t, 100, uc.limit)

	_, _ = do(t, h, http.MethodGet, handler.BasePath+"?offset=5&limit=7&relatedParty.id=cust-1", "")
	assert.Equal(t, 5, uc.offset)
	assert.Equal(t, 7, uc.limit)
	assert.Equal(t, "cust-1", uc.customer)
}

func TestRest_ListQuotesRejectsBadPaging(t *testing.T) {
	h := handler.NewRestHandler(&fakeUC{}).Handler()
	for _, q := range []string{"offset=-1", "offset=x", "limit=0", "limit=501", "limit=x"} {
		resp, _ := do(t, h, http.MethodGet, handler.BasePath+"?"+q, "")
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, q)
	}
}

func TestRest_ListQuotesFailure(t *testing.T) {
	resp, _ := do(t, handler.NewRestHandler(&fakeUC{listErr: errors.New("x")}).Handler(), http.MethodGet, handler.BasePath, "")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

func TestRest_UnknownPathIsAJSON404(t *testing.T) {
	resp, body := do(t, handler.NewRestHandler(&fakeUC{}).Handler(), http.MethodGet, "/nope", "")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.JSONEq(t, `{"code":"notFound","reason":"no such resource"}`, body)
}

type failingWriter struct{ header http.Header }

func (w *failingWriter) Header() http.Header       { return w.header }
func (w *failingWriter) WriteHeader(int)           {}
func (w *failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestRest_ABrokenConnectionIsLoggedNotFatal(t *testing.T) {
	h := handler.NewRestHandler(&fakeUC{}).Handler()
	assert.NotPanics(t, func() {
		h.ServeHTTP(&failingWriter{header: http.Header{}}, httptest.NewRequest(http.MethodGet, handler.BasePath, nil))
	})
}

func TestRest_ACartWithAFeeCarriesItAsAOneTimePriceNextToTheRecurringTotal(t *testing.T) {
	q := sampleQuote()
	q.Items[0].OneTime = &domain.OneTimeFee{UnitAmount: 99, TaxRate: 0.24, Net: 198, Tax: 47.52}
	q.Totals.OneTime = &domain.OneTimeTotal{Net: 198, Tax: 47.52, Gross: 245.52, TaxRate: 0.24}
	uc := &fakeUC{quote: q, now: t0.Add(2 * time.Hour)}

	_, body := do(t, handler.NewRestHandler(uc).Handler(), http.MethodGet, handler.BasePath+"/q1", "")

	assert.JSONEq(t, `[{"priceType":"unitPrice","price":{"dutyFreeAmount":{"unit":"EUR","value":15.99}}},
		{"priceType":"oneTime","price":{"dutyFreeAmount":{"unit":"EUR","value":99},"taxRate":0.24}}]`,
		gjson(t, body, "quoteItem", 0, "quoteItemPrice"))
	assert.JSONEq(t, `[{"priceType":"total","price":{"dutyFreeAmount":{"unit":"EUR","value":31.98},
			"taxIncludedAmount":{"unit":"EUR","value":39.66},"taxRate":0.24}},
		{"priceType":"oneTime","price":{"dutyFreeAmount":{"unit":"EUR","value":198},
			"taxIncludedAmount":{"unit":"EUR","value":245.52},"taxRate":0.24}}]`,
		gjson(t, body, "quoteTotalPrice"))
}

func TestRest_ADiscountedItemCarriesItsPriceAlterationOnTheUnitPrice(t *testing.T) {
	q := sampleQuote()
	q.Items[0].PriceAlterations = []domain.PriceAlteration{
		{Name: "VIP tier discount", PriceType: "recurring", Price: domain.AlterationPrice{DutyFreeAmount: domain.Money{Unit: "EUR", Value: -4}}}}
	uc := &fakeUC{quote: q, now: t0.Add(2 * time.Hour)}

	_, body := do(t, handler.NewRestHandler(uc).Handler(), http.MethodGet, handler.BasePath+"/q1", "")

	assert.JSONEq(t, `[{"priceType":"unitPrice","price":{"dutyFreeAmount":{"unit":"EUR","value":15.99}},
		"priceAlteration":[{"name":"VIP tier discount","priceType":"recurring","price":{"dutyFreeAmount":{"unit":"EUR","value":-4}}}]}]`,
		gjson(t, body, "quoteItem", 0, "quoteItemPrice"))
}

// A quote of mixed-rate lines shows each line's own VAT rate on its unitPrice (TMF648 Price.taxRate);
// a line whose rate is unknown (priced before the cart published it) shows none, never a 0% rate.
func TestRest_EachLineShowsItsOwnTaxRateOnTheUnitPrice(t *testing.T) {
	zero, reduced := 0.0, 0.1
	q := sampleQuote()
	q.Items = []domain.Item{
		{ID: "i1", OfferingID: "a", Quantity: 1, UnitAmount: 10, Currency: "EUR", TaxRate: &reduced},
		{ID: "i2", OfferingID: "b", Quantity: 1, UnitAmount: 20, Currency: "EUR", TaxRate: &zero},
		{ID: "i3", OfferingID: "c", Quantity: 1, UnitAmount: 30, Currency: "EUR"},
	}
	uc := &fakeUC{quote: q, now: t0.Add(2 * time.Hour)}

	_, body := do(t, handler.NewRestHandler(uc).Handler(), http.MethodGet, handler.BasePath+"/q1", "")

	assert.JSONEq(t, `[{"priceType":"unitPrice","price":{"dutyFreeAmount":{"unit":"EUR","value":10},"taxRate":0.1}}]`, gjson(t, body, "quoteItem", 0, "quoteItemPrice"))
	assert.JSONEq(t, `[{"priceType":"unitPrice","price":{"dutyFreeAmount":{"unit":"EUR","value":20},"taxRate":0}}]`, gjson(t, body, "quoteItem", 1, "quoteItemPrice"))
	assert.JSONEq(t, `[{"priceType":"unitPrice","price":{"dutyFreeAmount":{"unit":"EUR","value":30}}}]`, gjson(t, body, "quoteItem", 2, "quoteItemPrice"))
}

// gjson returns the value at path (object keys and array indexes) of a JSON body, re-encoded.
func gjson(t *testing.T, body string, path ...any) string {
	t.Helper()
	var v any
	require.NoError(t, json.Unmarshal([]byte(body), &v))
	for _, p := range path {
		switch k := p.(type) {
		case string:
			v = v.(map[string]any)[k]
		case int:
			v = v.([]any)[k]
		}
	}
	out, err := json.Marshal(v)
	require.NoError(t, err)
	return string(out)
}
