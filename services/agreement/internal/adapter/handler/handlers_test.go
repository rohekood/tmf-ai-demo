package handler_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/agreement/internal/adapter/handler"
	"tmf/services/agreement/internal/core/domain"
	"tmf/services/agreement/internal/core/ports"
)

// agreementID is a canonical UUID: the handler refuses any other spelling of a path id.
const orderID = "5c1f0e7a-2b3d-4a6c-9d8e-1f2a3b4c5d6e"
const agreementID = "0b9a3f5e-6c1d-4e0a-8f2b-7d4c1a9e5b30"

type fakeUC struct {
	getCalls  int
	events    []domain.OrderCompletedEvent
	err       error
	agreement domain.Agreement
	list      []domain.Agreement
	filter    ports.Filter
	offset    int
	limit     int
	listErr   error
	signed    [3]string
	signErr   error

	signedCalls int
}

func (f *fakeUC) OrderCompleted(_ context.Context, e domain.OrderCompletedEvent) error {
	f.events = append(f.events, e)
	return f.err
}

func (f *fakeUC) GetAgreement(context.Context, string) (domain.Agreement, error) {
	f.getCalls++
	return f.agreement, f.err
}

func (f *fakeUC) ListAgreements(_ context.Context, flt ports.Filter, offset, limit int) ([]domain.Agreement, error) {
	f.filter, f.offset, f.limit = flt, offset, limit
	return f.list, f.listErr
}

func (f *fakeUC) SignAgreement(_ context.Context, id, state, representation string) (domain.Agreement, error) {
	f.signedCalls++
	f.signed = [3]string{id, state, representation}
	return f.agreement, f.signErr
}

func TestHandleOrderCompleted_PassesTheEventToTheUseCase(t *testing.T) {
	uc := &fakeUC{}

	require.NoError(t, handler.NewEventHandler(uc).HandleOrderCompleted(context.Background(),
		[]byte(`{"sagaId":"s1","orderId":"o1","cartId":"c1","customerId":"cust","items":[{"id":"i1","offeringId":"off"}]}`)))

	assert.Equal(t, []domain.OrderCompletedEvent{{
		SagaID: "s1", OrderID: "o1", CustomerID: "cust", Items: []byte(`[{"id":"i1","offeringId":"off"}]`),
	}}, uc.events)
}

func TestHandleOrderCompleted_AnEmptyCustomerIsAcceptedAndWarned(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	uc := &fakeUC{}

	require.NoError(t, handler.NewEventHandler(uc).HandleOrderCompleted(context.Background(),
		[]byte(`{"sagaId":"s1","orderId":"o1","items":[]}`)))

	require.Len(t, uc.events, 1)
	assert.Equal(t, "", uc.events[0].CustomerID)
	assert.Contains(t, buf.String(), `"level":"WARN"`)
	assert.Contains(t, buf.String(), `"orderId":"o1"`)
}

func TestHandleOrderCompleted_ACustomerIsNotWarned(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	require.NoError(t, handler.NewEventHandler(&fakeUC{}).HandleOrderCompleted(context.Background(),
		[]byte(`{"orderId":"o1","customerId":"c"}`)))

	assert.Empty(t, buf.String())
}

func TestHandleOrderCompleted_ARejectedEventWithoutCustomerIsNotWarned(t *testing.T) {
	for name, ucErr := range map[string]error{"invalid": domain.ErrInvalidEvent, "transient": errors.New("db down")} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			err := handler.NewEventHandler(&fakeUC{err: ucErr}).HandleOrderCompleted(context.Background(),
				[]byte(`{"orderId":"o1"}`))

			require.Error(t, err)
			assert.Empty(t, buf.String())
		})
	}
}

func TestHandleOrderCompleted_ErrorClassification(t *testing.T) {
	boom := errors.New("db down")
	cases := []struct {
		name      string
		payload   string
		err       error
		permanent bool
	}{
		{"not JSON", "{", nil, true},
		{"invalid event", `{"orderId":"nope"}`, domain.ErrInvalidEvent, true},
		{"transient failure", `{"orderId":"nope"}`, boom, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := handler.NewEventHandler(&fakeUC{err: tc.err}).HandleOrderCompleted(context.Background(), []byte(tc.payload))

			require.Error(t, err)
			assert.Equal(t, tc.permanent, errors.Is(err, rabbitmq.ErrPermanent), "permanent: %v", err)
		})
	}
}

func get(t *testing.T, h http.Handler, path string) (*http.Response, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	body, err := io.ReadAll(rec.Result().Body)
	require.NoError(t, err)
	return rec.Result(), string(body)
}

var (
	created  = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	signedAt = created.Add(time.Hour)
)

func sampleAgreement() domain.Agreement {
	return domain.Agreement{
		ID: agreementID, OrderID: "o1", CustomerID: "u1", Name: "Customer agreement for order o1", Type: domain.TypeCustomer,
		Version: 1, Items: []domain.Item{{ID: "i1", OfferingID: "off"}, {ID: "i2"}},
		Terms:     []domain.Term{{ID: "t1", Description: "be nice"}},
		ValidFrom: created, ValidUntil: created.Add(24 * time.Hour),
		SignatureState: domain.SignatureAwaiting, CreatedAt: created, UpdatedAt: created,
	}
}

func TestRest_GetAgreementIsTMF651(t *testing.T) {
	uc := &fakeUC{agreement: sampleAgreement()}

	resp, body := get(t, handler.NewRestHandler(uc).Handler(), handler.BasePath+"/"+agreementID)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
	assert.JSONEq(t, `{"id":"`+agreementID+`","href":"`+handler.BasePath+`/`+agreementID+`","name":"Customer agreement for order o1",
		"agreementType":"customer","status":"inProgress","version":1,
		"validFor":{"startDateTime":"2026-12-01T10:00:00Z","endDateTime":"2026-12-02T10:00:00Z"},
		"engagedParty":[{"id":"u1","role":"customer"}],
		"agreementItem":[
			{"id":"i1","productOffering":[{"id":"off"}],"termOrCondition":[{"id":"t1","description":"be nice"}]},
			{"id":"i2","termOrCondition":[{"id":"t1","description":"be nice"}]}],
		"agreementAuthorization":[{"state":"awaiting"}],
		"productOrder":{"id":"o1","href":"/tmf-api/productOrderingManagement/v4/productOrder/o1"},
		"createdDate":"2026-12-01T10:00:00Z","@type":"Agreement"}`, body)
}

func TestRest_ASignedAgreementShowsTheSignature(t *testing.T) {
	a := sampleAgreement()
	a.SignatureState, a.SignatureRepresentation, a.SignedAt = domain.SignatureSigned, domain.RepresentationWritten, &signedAt

	_, body := get(t, handler.NewRestHandler(&fakeUC{agreement: a}).Handler(), handler.BasePath+"/"+agreementID)

	assert.Contains(t, body, `"status":"approved"`)
	assert.Contains(t, body, `"agreementAuthorization":[{"state":"signed","signatureRepresentation":"written","date":"2026-12-01T11:00:00Z"}]`)
}

func TestRest_AnAgreementWithoutCustomerOrItemsStillCarriesItsTerms(t *testing.T) {
	a := sampleAgreement()
	a.CustomerID, a.Items = "", nil

	_, body := get(t, handler.NewRestHandler(&fakeUC{agreement: a}).Handler(), handler.BasePath+"/"+agreementID)

	assert.NotContains(t, body, "engagedParty")
	assert.Contains(t, body, `"agreementItem":[{"termOrCondition":[{"id":"t1","description":"be nice"}]}]`)
}

func TestRest_GetAgreementFailures(t *testing.T) {
	h := func(err error) http.Handler { return handler.NewRestHandler(&fakeUC{err: err}).Handler() }

	resp, body := get(t, h(domain.ErrNotFound), handler.BasePath+"/"+agreementID)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	assert.JSONEq(t, `{"code":"notFound","reason":"agreement not found"}`, body)

	resp, body = get(t, h(errors.New("db password leaked")), handler.BasePath+"/"+agreementID)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.NotContains(t, body, "leaked")
}

func TestRest_ListAgreementsPagesFiltersAndCounts(t *testing.T) {
	uc := &fakeUC{list: []domain.Agreement{{ID: "a"}, {ID: "b"}}}
	h := handler.NewRestHandler(uc).Handler()

	resp, body := get(t, h, handler.BasePath)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "2", resp.Header.Get("X-Result-Count"))
	assert.Contains(t, body, `"id":"a"`)
	assert.Equal(t, ports.Filter{}, uc.filter)
	assert.Equal(t, 0, uc.offset)
	assert.Equal(t, 100, uc.limit)

	_, _ = get(t, h, handler.BasePath+"?offset=5&limit=7&engagedParty.id=cust-1&productOrder.id="+orderID)
	assert.Equal(t, 5, uc.offset)
	assert.Equal(t, 7, uc.limit)
	assert.Equal(t, ports.Filter{CustomerID: "cust-1", OrderID: orderID}, uc.filter)
}

func TestRest_ListAgreementsRejectsAMalformedOrderFilter(t *testing.T) {
	uc := &fakeUC{}
	h := handler.NewRestHandler(uc).Handler()
	for _, v := range []string{"ord-1", strings.ToUpper(orderID), strings.ReplaceAll(orderID, "-", "")} {
		resp, body := get(t, h, handler.BasePath+"?productOrder.id="+v)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, v)
		assert.JSONEq(t, `{"code":"badRequest","reason":"productOrder.id must be a canonical UUID"}`, body)
	}
	assert.Equal(t, ports.Filter{}, uc.filter, "the use case is never called")
}

func TestRest_MalformedPathIDIsA404BeforeTheUseCase(t *testing.T) {
	uc := &fakeUC{}
	h := handler.NewRestHandler(uc).Handler()
	for _, id := range []string{
		strings.ToUpper(agreementID), strings.ReplaceAll(agreementID, "-", ""), "{" + agreementID + "}",
		"urn:uuid:" + agreementID, "not-a-uuid", "a1",
	} {
		resp, body := get(t, h, handler.BasePath+"/"+id)
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, id)
		assert.JSONEq(t, `{"code":"notFound","reason":"agreement not found"}`, body)

		resp, _ = patch(t, h, handler.BasePath+"/"+id, `{"agreementAuthorization":[{"state":"signed"}]}`)
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, id)
	}
	assert.Zero(t, uc.getCalls)
	assert.Zero(t, uc.signedCalls)
}

func TestRest_ListAgreementsRejectsBadPaging(t *testing.T) {
	h := handler.NewRestHandler(&fakeUC{}).Handler()
	for _, q := range []string{"offset=-1", "offset=x", "limit=0", "limit=501", "limit=x"} {
		resp, _ := get(t, h, handler.BasePath+"?"+q)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, q)
	}
}

func TestRest_ListAgreementsFailure(t *testing.T) {
	resp, _ := get(t, handler.NewRestHandler(&fakeUC{listErr: errors.New("x")}).Handler(), handler.BasePath)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

func patch(t *testing.T, h http.Handler, path, body string) (*http.Response, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPatch, path, strings.NewReader(body)))
	out, err := io.ReadAll(rec.Result().Body)
	require.NoError(t, err)
	return rec.Result(), string(out)
}

func TestRest_PatchAnswersTheSignature(t *testing.T) {
	a := sampleAgreement()
	a.SignatureState, a.SignatureRepresentation, a.SignedAt = domain.SignatureSigned, domain.RepresentationDigital, &signedAt
	uc := &fakeUC{agreement: a}

	resp, body := patch(t, handler.NewRestHandler(uc).Handler(), handler.BasePath+"/"+agreementID,
		`{"agreementAuthorization":[{"state":"signed","signatureRepresentation":"digital"}]}`)

	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, [3]string{agreementID, "signed", "digital"}, uc.signed)
	assert.Contains(t, body, `"status":"approved"`)

	_, _ = patch(t, handler.NewRestHandler(uc).Handler(), handler.BasePath+"/"+agreementID, `{"agreementAuthorization":[{"state":"declined"}]}`)
	assert.Equal(t, [3]string{agreementID, "declined", ""}, uc.signed, "the representation is optional")
}

func TestRest_PatchRejectsAMalformedBody(t *testing.T) {
	h := handler.NewRestHandler(&fakeUC{}).Handler()
	for name, body := range map[string]string{
		"not JSON":           "{",
		"empty":              "{}",
		"no authorization":   `{"agreementAuthorization":[]}`,
		"two authorizations": `{"agreementAuthorization":[{"state":"signed"},{"state":"declined"}]}`,
		"another field":      `{"name":"renamed","agreementAuthorization":[{"state":"signed"}]}`,
		"unknown field":      `{"agreementAuthorization":[{"state":"signed","date":"2026-01-01T00:00:00Z"}]}`,
	} {
		resp, _ := patch(t, h, handler.BasePath+"/"+agreementID, body)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, name)
	}
}

func TestRest_PatchFailures(t *testing.T) {
	const body = `{"agreementAuthorization":[{"state":"signed"}]}`
	cases := []struct {
		err    error
		status int
		code   string
	}{
		{domain.ErrNotFound, http.StatusNotFound, "notFound"},
		{domain.ErrInvalidSignature, http.StatusBadRequest, "badRequest"},
		{domain.ErrInvalidTransition, http.StatusConflict, "invalidTransition"},
		{domain.ErrExpired, http.StatusConflict, "agreementExpired"},
		{domain.ErrCustomerErased, http.StatusConflict, "customerErased"},
		{errors.New("db password leaked"), http.StatusInternalServerError, "internalError"},
	}
	for _, tc := range cases {
		resp, out := patch(t, handler.NewRestHandler(&fakeUC{signErr: tc.err}).Handler(), handler.BasePath+"/"+agreementID, body)
		assert.Equal(t, tc.status, resp.StatusCode, tc.err)
		assert.Contains(t, out, `"code":"`+tc.code+`"`)
		assert.NotContains(t, out, "leaked")
	}
}

func TestRest_UnknownPathIsAJSON404(t *testing.T) {
	resp, body := get(t, handler.NewRestHandler(&fakeUC{}).Handler(), "/nope")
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
