package handler_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/geo-address/internal/adapter/handler"
)

// An address is personal data: nothing the handlers log may carry the street, the house number
// or the address id (sealed, but still not something to log). This test is not parallel because it
// swaps the default logger the HTTP handler writes to.
func TestHandlersNeverLogTheAddress(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	prev := slog.Default()
	slog.SetDefault(log)
	t.Cleanup(func() { slog.SetDefault(prev) })

	const street, number = "Confidential Allee", "7741"
	validBody := `{"submittedGeographicAddress":{"streetName":"` + street + `","streetNr":"` + number + `","city":"Berlin","postcode":"10115","country":"DE"}}`

	// HTTP: valid, invalid, malformed, unknown id, and an answer that cannot be written.
	mux := http.NewServeMux()
	now := func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	handler.NewHTTP(service(), now).Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, validationPath, strings.NewReader(validBody)))
	require.Equal(t, http.StatusCreated, rec.Code)
	var issued struct {
		Valid struct {
			ID string `json:"id"`
		} `json:"validGeographicAddress"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &issued))
	id := issued.Valid.ID
	require.NotEmpty(t, id)
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodPost, validationPath, strings.NewReader(`{"submittedGeographicAddress":{"streetName":"`+street+`","streetNr":"`+number+`","postcode":"!"}}`)),
		httptest.NewRequest(http.MethodPost, validationPath, strings.NewReader(`{"streetName":"`+street)),
		httptest.NewRequest(http.MethodGet, addressPath+id, nil),
	} {
		mux.ServeHTTP(httptest.NewRecorder(), r)
	}
	mux.ServeHTTP(&brokenWriter{*httptest.NewRecorder()}, httptest.NewRequest(http.MethodGet, addressPath+id, nil))
	// A failing register is logged too, and the log carries the failure, not the address.
	reg.err = errors.New("register is down")
	t.Cleanup(func() { reg.err = nil })
	mux.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, validationPath, strings.NewReader(validBody)))

	// Stored checks and validations: create, read, list, unknown, and a store that fails.
	const spec = "ConfidentialSpec"
	checkBody := `{"serviceQualificationItem":[{"id":"1","service":{"serviceSpecification":{"id":"` + spec + `"},"place":[{"streetName":"` + street + `","streetNr":"` + number + `","city":"Berlin"}]}}]}`
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, checkPath, strings.NewReader(checkBody)))
	require.Equal(t, http.StatusCreated, rec.Code)
	var created struct {
		ID   string `json:"id"`
		Href string `json:"href"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created))
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodGet, created.Href, nil),
		httptest.NewRequest(http.MethodGet, checkPath+"?serviceSpecification.id="+spec, nil),
		httptest.NewRequest(http.MethodGet, checkPath+"?serviceSpecification.id="+spec+"&limit=0", nil),
		httptest.NewRequest(http.MethodGet, checkPath+"/"+spec, nil),
		httptest.NewRequest(http.MethodGet, validationPath+"/"+spec, nil),
	} {
		mux.ServeHTTP(httptest.NewRecorder(), r)
	}
	recs.err = errors.New("records are down")
	t.Cleanup(func() { recs.err = nil })
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodPost, checkPath, strings.NewReader(checkBody)),
		httptest.NewRequest(http.MethodPost, validationPath, strings.NewReader(validBody)),
		httptest.NewRequest(http.MethodGet, created.Href, nil),
		httptest.NewRequest(http.MethodGet, checkPath+"?serviceSpecification.id="+spec, nil),
	} {
		mux.ServeHTTP(httptest.NewRecorder(), r)
	}
	recs.err = nil

	// RPC: in footprint, out of footprint, invalid, malformed.
	pub := &fakePublisher{}
	rpc := handler.NewRPC(service(), pub, log)
	for _, payload := range []string{
		`{"address":{"street":"` + street + `","number":"` + number + `","city":"Berlin","zip":"10115"}}`,
		`{"address":{"street":"` + street + `","number":"` + number + `","city":"Nowhere"}}`,
		`{"address":{"street":"` + street + `","number":"` + number + `"}}`,
		`{"address":{"street":"` + street,
	} {
		require.NoError(t, rpc.HandleGeographyCheck(replyCtx(), []byte(payload)))
	}

	logged := buf.String()
	assert.Contains(t, logged, "register is down")
	assert.Contains(t, logged, "records are down")
	assert.NotEmpty(t, logged, "the guard is only meaningful if something was logged")
	for _, leak := range []string{street, number, id, spec, created.ID} {
		assert.NotContains(t, logged, leak)
	}
}
