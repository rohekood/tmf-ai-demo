package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/geo-address/internal/adapter/gis"
	"tmf/services/geo-address/internal/adapter/handler"
	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/usecase"
)

// rangedGazetteer knows Main St by two sides and Plaza as a whole street; err fails Ranges.
type rangedGazetteer struct{ err error }

func (rangedGazetteer) Lookup(context.Context, domain.Address) (domain.Coverage, bool, error) {
	return domain.Coverage{}, false, nil
}

func (g rangedGazetteer) Ranges(_ context.Context, a domain.Address) ([]domain.Range, error) {
	switch {
	case g.err != nil:
		return nil, g.err
	case a.Street == "Main St" && a.City == "Berlin":
		return []domain.Range{{From: 2, To: 98, Parity: "even"}, {From: 1, To: 99, Parity: "odd"}}, nil
	case a.Street == "Long Rd":
		var out []domain.Range
		for n := 40; n >= 0; n -= 10 { // 0-9, 10-19, ... 40-49: five ranges, the first starts at 0
			out = append(out, domain.Range{From: n, To: n + 9, Parity: "all"})
		}
		return append(out, domain.Range{From: 50, To: 59, Parity: "all"}, domain.Range{From: 60, To: 69, Parity: "all"}), nil
	case a.Street == "Plaza":
		return []domain.Range{{Whole: true, Parity: "all"}}, nil
	}
	return nil, nil
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	return out
}

func partialServer(g rangedGazetteer) (http.Handler, *memRegister, *memRecords) {
	reg, recs := newMemRegister(), newMemRecords()
	mux := http.NewServeMux()
	now := func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	svc := usecase.New(gis.NewStandIn(domain.NewFootprint([]string{"Nowhere"}), g, false), reg, recs, nil)
	handler.NewHTTP(svc, now).Register(mux)
	return mux, reg, recs
}

func post(t *testing.T, h http.Handler, method, path, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec, decodeBody(t, rec)
}

func TestPartialValidationNamesTheMissingHouseNumber(t *testing.T) {
	h, reg, _ := partialServer(rangedGazetteer{})
	rec, out := post(t, h, http.MethodPost, validationPath, `{"submittedGeographicAddress":{"streetName":" Main St ","city":"Berlin","postcode":"10115"}}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "partial", out["validationResult"])
	assert.Equal(t, "done", out["validationState"])
	assert.NotContains(t, out, "validGeographicAddress", "a partial address has no id")
	assert.NotContains(t, out, "validationFailures")
	assert.NotContains(t, out, "alternateGeographicAddress", "alternatives are only given when asked for")
	assert.Equal(t, []any{map[string]any{"field": "number", "reason": domain.MissingNumber.Reason}}, out["validationMissing"])
	assert.Equal(t, "Main St", out["submittedGeographicAddress"].(map[string]any)["streetName"])
	assert.Empty(t, reg.byID, "nothing was registered")

	rec, got := post(t, h, http.MethodGet, out["href"].(string), "")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, out, got, "the stored validation is the answer")
}

func TestProvideAlternativeListsTheCandidatesWithoutIssuingIDs(t *testing.T) {
	h, reg, _ := partialServer(rangedGazetteer{})
	rec, out := post(t, h, http.MethodPost, validationPath,
		`{"provideAlternative":true,"submittedGeographicAddress":{"streetName":"Main St","city":"Berlin","postcode":"10115","country":"DE"}}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "partial", out["validationResult"])
	assert.Equal(t, []any{
		map[string]any{"@type": "GeographicAddress", "streetName": "Main St", "streetNr": "1", "city": "Berlin", "postcode": "10115", "country": "DE"},
		map[string]any{"@type": "GeographicAddress", "streetName": "Main St", "streetNr": "2", "city": "Berlin", "postcode": "10115", "country": "DE"},
	}, out["alternateGeographicAddress"], "ascending, without id or href")
	assert.Empty(t, reg.byID, "no id is issued for an alternative")

	rec, got := post(t, h, http.MethodGet, out["href"].(string), "")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, out, got, "the stored validation lists the alternatives")

	// The client picks one: submitting it is a success and issues its id.
	rec, picked := post(t, h, http.MethodPost, validationPath,
		`{"submittedGeographicAddress":{"streetName":"Main St","streetNr":"2","city":"Berlin","postcode":"10115","country":"DE"}}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "success", picked["validationResult"])
	assert.Len(t, reg.byID, 1)
}

// The alternatives are cut at domain.MaxAlternatives and TMF673 has no place to say so: the
// answer carries no truncation marker (the limit is documented in the architecture doc), and the
// lowest numbers are the ones kept. A range starting at 0 offers 1, never 0.
func TestAlternativesAreCutSilentlyAtTheLimitAndSkipZero(t *testing.T) {
	h, _, _ := partialServer(rangedGazetteer{})
	rec, out := post(t, h, http.MethodPost, validationPath,
		`{"provideAlternative":true,"submittedGeographicAddress":{"streetName":"Long Rd","city":"Berlin"}}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	var numbers []any
	for _, a := range out["alternateGeographicAddress"].([]any) {
		numbers = append(numbers, a.(map[string]any)["streetNr"])
	}
	assert.Equal(t, []any{"1", "10", "20", "30", "40"}, numbers)
	assert.Len(t, numbers, domain.MaxAlternatives)
	for key := range out {
		assert.NotContains(t, strings.ToLower(key), "trunc", "no truncation marker: the limit is documented instead")
	}
}

func TestProvideAlternativeIsEchoedOnTheStoredValidation(t *testing.T) {
	h, _, _ := partialServer(rangedGazetteer{})
	for _, ask := range []bool{true, false} {
		body := `{"provideAlternative":` + strconv.FormatBool(ask) + `,"submittedGeographicAddress":{"streetName":"Main St","city":"Berlin"}}`
		rec, out := post(t, h, http.MethodPost, validationPath, body)
		require.Equal(t, http.StatusCreated, rec.Code)
		if ask {
			assert.Equal(t, true, out["provideAlternative"])
		} else {
			assert.NotContains(t, out, "provideAlternative", "false is the default and is omitted")
		}
		_, got := post(t, h, http.MethodGet, out["href"].(string), "")
		assert.Equal(t, out, got)
	}
	// Asked for on an address that needs no alternatives: still echoed, it is what was asked.
	_, out := post(t, h, http.MethodPost, validationPath, `{"provideAlternative":true,"submittedGeographicAddress":{"streetName":"Main St","streetNr":"7","city":"Berlin"}}`)
	assert.Equal(t, true, out["provideAlternative"])
}

func TestProvideAlternativeIsHarmlessWhenNothingIsMissing(t *testing.T) {
	h, _, _ := partialServer(rangedGazetteer{})
	for name, body := range map[string]string{
		"numbered":                          `{"provideAlternative":true,"submittedGeographicAddress":{"streetName":"Main St","streetNr":"7","city":"Berlin"}}`,
		"whole street":                      `{"provideAlternative":true,"submittedGeographicAddress":{"streetName":"Plaza","city":"Berlin"}}`,
		"no gazetteer entries for the city": `{"provideAlternative":true,"submittedGeographicAddress":{"streetName":"Main St","city":"Munich"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			rec, out := post(t, h, http.MethodPost, validationPath, body)
			require.Equal(t, http.StatusCreated, rec.Code)
			assert.Equal(t, "success", out["validationResult"])
			assert.NotContains(t, out, "alternateGeographicAddress")
			assert.NotContains(t, out, "validationMissing")
		})
	}
	rec, out := post(t, h, http.MethodPost, validationPath, `{"provideAlternative":true,"submittedGeographicAddress":{"streetName":"Main St"}}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "fail", out["validationResult"], "an invalid address fails, it is not partial")
	assert.NotContains(t, out, "alternateGeographicAddress")
}

func TestAGazetteerFailureOnValidationIsA500WithoutTheAddress(t *testing.T) {
	h, _, _ := partialServer(rangedGazetteer{err: errors.New("db down")})
	rec, _ := post(t, h, http.MethodPost, validationPath, `{"submittedGeographicAddress":{"streetName":"Main St","city":"Berlin"}}`)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.NotContains(t, rec.Body.String(), "Main St")
}

// The new paths log nothing about the address either (this test swaps the default logger, so it
// is not parallel).
func TestPartialValidationNeverLogsTheAddress(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	body := `{"provideAlternative":true,"submittedGeographicAddress":{"streetName":"Main St","city":"Berlin","postcode":"10115"}}`
	h, _, recs := partialServer(rangedGazetteer{})
	rec, out := post(t, h, http.MethodPost, validationPath, body)
	require.Equal(t, http.StatusCreated, rec.Code)
	post(t, h, http.MethodGet, out["href"].(string), "")
	recs.err = errors.New("records are down")
	post(t, h, http.MethodPost, validationPath, body)
	post(t, h, http.MethodGet, out["href"].(string), "")
	h, _, _ = partialServer(rangedGazetteer{err: errors.New("gazetteer is down")})
	post(t, h, http.MethodPost, validationPath, body)

	logged := buf.String()
	assert.Contains(t, logged, "records are down")
	assert.Contains(t, logged, "gazetteer is down")
	for _, leak := range []string{"Main St", "10115"} {
		assert.NotContains(t, logged, leak)
	}
}
