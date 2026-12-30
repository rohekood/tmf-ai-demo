package metrics_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/assurance/internal/adapter/metrics"
)

type stats struct {
	count  int64
	oldest *time.Time
	err    error
}

func (s stats) PendingOrderStats(context.Context) (int64, *time.Time, error) {
	return s.count, s.oldest, s.err
}

func scrape(t *testing.T, s stats) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	metrics.Handler(s).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Code, rec.Body.String()
}

func TestHandler_ExposesThePendingRowsAndTheAgeOfTheOldest(t *testing.T) {
	oldest := time.Now().Add(-90 * time.Minute)
	code, body := scrape(t, stats{count: 3, oldest: &oldest})

	assert.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, "assurance_order_sla_pending 3\n")
	var age float64
	for _, line := range strings.Split(body, "\n") {
		if v, ok := strings.CutPrefix(line, "assurance_order_sla_pending_oldest_age_seconds "); ok {
			require.NoError(t, parseFloat(v, &age))
		}
	}
	assert.InDelta(t, 5400, age, 30, "90 minutes")
	assert.Contains(t, body, "go_goroutines", "the runtime collectors are served too")
}

func TestCollector_NoPendingRowsIsZeroAndAFutureDateIsNotNegative(t *testing.T) {
	_, body := scrape(t, stats{})
	assert.Contains(t, body, "assurance_order_sla_pending 0\n")
	assert.Contains(t, body, "assurance_order_sla_pending_oldest_age_seconds 0\n")

	future := time.Now().Add(time.Hour)
	_, body = scrape(t, stats{count: 1, oldest: &future})
	assert.Contains(t, body, "assurance_order_sla_pending_oldest_age_seconds 0\n", "clock skew never gives a negative age")
}

func TestCollector_AFailedReadIsAScrapeErrorNotAZero(t *testing.T) {
	code, body := scrape(t, stats{err: errors.New("db down")})
	assert.Equal(t, http.StatusInternalServerError, code)
	assert.NotContains(t, body, "assurance_order_sla_pending 0")
}

func parseFloat(s string, f *float64) error {
	v, err := strconv.ParseFloat(s, 64)
	*f = v
	return err
}
