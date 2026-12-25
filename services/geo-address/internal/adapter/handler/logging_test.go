package handler_test

import (
	"bytes"
	"encoding/base64"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/geo-address/internal/adapter/handler"
	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/usecase"
)

// An address is personal data: nothing the handlers log may carry the street, the house number
// or the address id (the base64url of the full address). This test is not parallel because it
// swaps the default logger the HTTP handler writes to.
func TestHandlersNeverLogTheAddress(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	prev := slog.Default()
	slog.SetDefault(log)
	t.Cleanup(func() { slog.SetDefault(prev) })

	const street, number = "Confidential Allee", "7741"
	id := base64.RawURLEncoding.EncodeToString([]byte(street + "|" + number))
	validBody := `{"submittedGeographicAddress":{"streetName":"` + street + `","streetNr":"` + number + `","city":"Berlin","postcode":"10115","country":"DE"}}`

	// HTTP: valid, invalid, malformed, unknown id, and an answer that cannot be written.
	mux := http.NewServeMux()
	now := func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	handler.NewHTTP(usecase.New(domain.NewFootprint([]string{"Nowhere"})), now, func() string { return "res-1" }).Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, validationPath, strings.NewReader(validBody)))
	require.Equal(t, http.StatusCreated, rec.Code)
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodPost, validationPath, strings.NewReader(`{"submittedGeographicAddress":{"streetName":"`+street+`","streetNr":"`+number+`","postcode":"!"}}`)),
		httptest.NewRequest(http.MethodPost, validationPath, strings.NewReader(`{"streetName":"`+street)),
		httptest.NewRequest(http.MethodGet, addressPath+id, nil),
	} {
		mux.ServeHTTP(httptest.NewRecorder(), r)
	}
	mux.ServeHTTP(&brokenWriter{*httptest.NewRecorder()}, httptest.NewRequest(http.MethodGet, addressPath+id, nil))

	// RPC: in footprint, out of footprint, invalid, malformed.
	pub := &fakePublisher{}
	rpc := handler.NewRPC(usecase.New(domain.NewFootprint([]string{"Nowhere"})), pub, log)
	for _, payload := range []string{
		`{"address":{"street":"` + street + `","number":"` + number + `","city":"Berlin","zip":"10115"}}`,
		`{"address":{"street":"` + street + `","number":"` + number + `","city":"Nowhere"}}`,
		`{"address":{"street":"` + street + `","number":"` + number + `"}}`,
		`{"address":{"street":"` + street,
	} {
		require.NoError(t, rpc.HandleGeographyCheck(replyCtx(), []byte(payload)))
	}

	logged := buf.String()
	assert.NotEmpty(t, logged, "the guard is only meaningful if something was logged")
	for _, leak := range []string{street, number, id} {
		assert.NotContains(t, logged, leak)
	}
}
