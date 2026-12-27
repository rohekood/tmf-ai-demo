package handler_test

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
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

// streetGazetteer covers Main St with its own zone and technology; err fails every lookup.
type streetGazetteer struct{ err error }

func (g streetGazetteer) Lookup(_ context.Context, a domain.Address) (domain.Coverage, bool, error) {
	if g.err != nil {
		return domain.Coverage{}, false, g.err
	}
	if a.Street == "Main St" {
		return domain.Coverage{Zone: "ZONE_B", Technology: "FTTH"}, true, nil
	}
	return domain.Coverage{}, false, nil
}

func (g streetGazetteer) Ranges(context.Context, domain.Address) ([]domain.Range, error) {
	return nil, g.err
}

func gazetteerService(g streetGazetteer, strict bool) *usecase.Address {
	return usecase.New(gis.NewStandIn(domain.NewFootprint([]string{"Nowhere"}), g, strict), newMemRegister(), newMemRecords(), nil)
}

func TestRPCAnswersWithTheGazetteerCoverageInTheSameShape(t *testing.T) {
	for name, tc := range map[string]struct {
		strict bool
		street string
		want   map[string]any
	}{
		"covered street":            {false, "Main St", map[string]any{"inFootprint": true, "zoneId": "ZONE_B", "technology": "FTTH"}},
		"not in gazetteer, default": {false, "Side St", map[string]any{"inFootprint": true, "zoneId": "ZONE_A", "technology": "GPON"}},
		"not in gazetteer, strict":  {true, "Side St", map[string]any{"inFootprint": false, "reason": "OUT_OF_FOOTPRINT"}},
	} {
		t.Run(name, func(t *testing.T) {
			pub := &fakePublisher{}
			rpc := handler.NewRPC(gazetteerService(streetGazetteer{}, tc.strict), pub, slog.Default())
			require.NoError(t, rpc.HandleGeographyCheck(replyCtx(), []byte(`{"address":{"street":"`+tc.street+`","city":"Berlin"}}`)))
			require.Len(t, pub.calls, 1)
			assert.Equal(t, tc.want, asMap(t, pub.calls[0].body))
		})
	}
}

// A failed lookup is not an answer: the query is retried, nothing is published.
func TestRPCRetriesWhenTheGazetteerFails(t *testing.T) {
	pub := &fakePublisher{}
	rpc := handler.NewRPC(gazetteerService(streetGazetteer{err: errors.New("db down")}, false), pub, slog.Default())
	err := rpc.HandleGeographyCheck(replyCtx(), []byte(`{"address":{"street":"Main St","city":"Berlin"}}`))
	assert.ErrorContains(t, err, "check feasibility: look up GIS: db down")
	assert.Empty(t, pub.calls)
}

func gazetteerServer(g streetGazetteer, strict bool) http.Handler {
	mux := http.NewServeMux()
	now := func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	handler.NewHTTP(gazetteerService(g, strict), now).Register(mux)
	return mux
}

func TestCheckServiceQualificationUsesTheGazetteer(t *testing.T) {
	body := `{"serviceQualificationItem":[{"id":"1","service":{"place":[{"streetName":"Main St","city":"Berlin"}]}}]}`
	rec := httptest.NewRecorder()
	gazetteerServer(streetGazetteer{}, false).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, checkPath, strings.NewReader(body)))
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Contains(t, rec.Body.String(), `{"name":"zoneId","value":"ZONE_B"}`)
	assert.Contains(t, rec.Body.String(), `{"name":"technology","value":"FTTH"}`)

	rec = httptest.NewRecorder()
	gazetteerServer(streetGazetteer{}, true).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, checkPath, strings.NewReader(strings.ReplaceAll(body, "Main St", "Side St"))))
	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Contains(t, rec.Body.String(), `"unqualified"`)
	assert.Contains(t, rec.Body.String(), `OUT_OF_FOOTPRINT`)
}

func TestCheckServiceQualificationFailsWhenTheGazetteerFails(t *testing.T) {
	body := `{"serviceQualificationItem":[{"id":"1","service":{"place":[{"streetName":"Main St","city":"Berlin"}]}}]}`
	rec := httptest.NewRecorder()
	gazetteerServer(streetGazetteer{err: errors.New("db down")}, false).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, checkPath, strings.NewReader(body)))
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.Contains(t, rec.Body.String(), "internal error")
	assert.NotContains(t, rec.Body.String(), "Main St")
}
