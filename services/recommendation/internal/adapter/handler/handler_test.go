package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/recommendation/internal/adapter/handler"
	"tmf/services/recommendation/internal/core/domain"
)

const path = "/tmf-api/recommendationManagement/v4/queryProductRecommendation"

type fakeSvc struct {
	items []domain.Item
	err   error
	gotID string
	gotN  int
}

func (f *fakeSvc) Recommend(_ context.Context, id string, limit int) ([]domain.Item, error) {
	f.gotID, f.gotN = id, limit
	return f.items, f.err
}

func do(t *testing.T, svc *fakeSvc, method, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	mux := http.NewServeMux()
	handler.NewHTTP(svc, func() string { return "q-1" }).Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

var upsell = domain.Item{
	Offering: domain.Offering{ID: "fiber-1000", Name: "Fiber Internet 1000", Recurring: 49.9, Currency: "EUR"},
	Type:     domain.TypeUpSell, Rule: domain.RuleNextTier, Reason: "next tier",
}

func TestQueryReturnsTheRankedItems(t *testing.T) {
	svc := &fakeSvc{items: []domain.Item{upsell, {Offering: domain.Offering{ID: "r", Name: "Router"}, Type: domain.TypeCrossSell, Rule: domain.RuleDevice, Reason: "device"}}}
	rec, out := do(t, svc, http.MethodPost, `{"relatedParty":[{"id":"c-1","role":"customer"}]}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	assert.Equal(t, "c-1", svc.gotID)
	assert.Equal(t, handler.DefaultLimit, svc.gotN)
	assert.Equal(t, "q-1", out["id"])
	assert.Equal(t, "QueryProductRecommendation", out["@type"])
	assert.Equal(t, []any{map[string]any{"id": "c-1", "role": "customer"}}, out["relatedParty"])

	items := out["recommendationItem"].([]any)
	require.Len(t, items, 2)
	first := items[0].(map[string]any)
	assert.Equal(t, map[string]any{
		"id": "1", "@type": "ProductRecommendationItem", "priority": float64(1),
		"productOffering":    map[string]any{"id": "fiber-1000", "name": "Fiber Internet 1000"},
		"recommendationType": "up-sell", "reasonCode": "UPSELL_NEXT_TIER", "reason": "next tier",
		"recurringPrice": map[string]any{"value": 49.9, "unit": "EUR"},
	}, first)
	second := items[1].(map[string]any)
	assert.Equal(t, float64(2), second["priority"])
	assert.NotContains(t, second, "recurringPrice", "an offering without a price shows none")
}

func TestNoRecommendationsIsAnEmptyList(t *testing.T) {
	rec, out := do(t, &fakeSvc{}, http.MethodPost, `{"relatedParty":[{"id":"c-1"}],"limit":20}`)
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, []any{}, out["recommendationItem"])
}

func TestCustomerSelection(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"role customer wins": {`{"relatedParty":[{"id":"x","role":"agent"},{"id":"c-2","role":"customer"},{"id":"y"}]}`, "c-2"},
		"no role is used":    {`{"relatedParty":[{"id":"x","role":"agent"},{"id":"c-3"}]}`, "c-3"},
	} {
		svc := &fakeSvc{}
		rec, _ := do(t, svc, http.MethodPost, tc.body)
		assert.Equal(t, http.StatusCreated, rec.Code, name)
		assert.Equal(t, tc.want, svc.gotID, name)
	}
}

func TestBadInputIsA400AndNeverReachesTheService(t *testing.T) {
	long := strings.Repeat("a", 129)
	for name, body := range map[string]string{
		"not json":      `{"relatedParty":`,
		"empty body":    ``,
		"no party":      `{}`,
		"only an agent": `{"relatedParty":[{"id":"x","role":"agent"}]}`,
		"empty id":      `{"relatedParty":[{"id":"","role":"customer"}]}`,
		"unsafe id":     `{"relatedParty":[{"id":"../x?y=1","role":"customer"}]}`,
		"leading dash":  `{"relatedParty":[{"id":"-x","role":"customer"}]}`,
		"id too long":   `{"relatedParty":[{"id":"` + long + `","role":"customer"}]}`,
		"limit zero":    `{"relatedParty":[{"id":"c"}],"limit":0}`,
		"limit big":     `{"relatedParty":[{"id":"c"}],"limit":21}`,
		"limit string":  `{"relatedParty":[{"id":"c"}],"limit":"3"}`,
	} {
		svc := &fakeSvc{}
		rec, out := do(t, svc, http.MethodPost, body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, name)
		assert.Equal(t, "400", out["status"], name)
		assert.NotEmpty(t, out["message"], name)
		assert.Empty(t, svc.gotID, name)
	}
}

func TestLimitIsPassedOn(t *testing.T) {
	svc := &fakeSvc{}
	do(t, svc, http.MethodPost, `{"relatedParty":[{"id":"c"}],"limit":3}`)
	assert.Equal(t, 3, svc.gotN)
}

func TestUnknownCustomerIs404(t *testing.T) {
	rec, out := do(t, &fakeSvc{err: fmt.Errorf("wrapped: %w", domain.ErrCustomerNotFound)}, http.MethodPost, `{"relatedParty":[{"id":"c"}]}`)
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "customer not found", out["message"])
}

func TestDependencyFailureIs502AndLeaksNothing(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	err := fmt.Errorf("%w: secret-internal-detail", domain.ErrDependency)
	rec, out := do(t, &fakeSvc{err: err}, http.MethodPost, `{"relatedParty":[{"id":"c"}]}`)
	assert.Equal(t, http.StatusBadGateway, rec.Code)
	assert.NotContains(t, rec.Body.String(), "secret-internal-detail")
	assert.Equal(t, "502", out["status"])
	assert.Contains(t, buf.String(), "secret-internal-detail", "the detail goes to the log")
	assert.Contains(t, buf.String(), "customerId=c")

	buf.Reset()
	_, _ = do(t, &fakeSvc{err: errors.New("x")}, http.MethodPost, `{"relatedParty":[{"id":"c"}]}`)
	assert.Contains(t, buf.String(), "recommendation failed")
}

func TestOnlyPostIsServed(t *testing.T) {
	rec, _ := do(t, &fakeSvc{}, http.MethodGet, "")
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestSuccessLogsOnlyTheOpaqueIdAndCount(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)
	do(t, &fakeSvc{items: []domain.Item{upsell}}, http.MethodPost, `{"relatedParty":[{"id":"c-1"}]}`)
	assert.Contains(t, buf.String(), "customerId=c-1")
	assert.Contains(t, buf.String(), "items=1")
	assert.NotContains(t, buf.String(), "Fiber Internet 1000")
}

type brokenWriter struct{ httptest.ResponseRecorder }

func (*brokenWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestAnUnwritableAnswerIsLoggedNotFatal(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	mux := http.NewServeMux()
	handler.NewHTTP(&fakeSvc{}, func() string { return "q" }).Register(mux)
	mux.ServeHTTP(&brokenWriter{*httptest.NewRecorder()}, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"relatedParty":[{"id":"c"}]}`)))
	assert.Contains(t, buf.String(), "failed to encode response")
}
