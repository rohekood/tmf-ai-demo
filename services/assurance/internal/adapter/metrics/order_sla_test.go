package metrics_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

type countingStats struct {
	calls   atomic.Int64
	release chan struct{}
	err     error
}

func (s *countingStats) PendingOrderStats(context.Context) (int64, *time.Time, error) {
	n := s.calls.Add(1)
	if s.release != nil {
		<-s.release
	}
	return n, nil, s.err
}

func scrapeAt(h http.Handler) (int, string) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Code, rec.Body.String()
}

func TestCollector_ConcurrentScrapesShareOneQuery(t *testing.T) {
	s := &countingStats{release: make(chan struct{})}
	h := metrics.HandlerAt(s, time.Now)
	var wg sync.WaitGroup
	bodies := make([]string, 20)
	for i := range bodies {
		wg.Add(1)
		go func() { defer wg.Done(); _, bodies[i] = scrapeAt(h) }()
	}
	require.Eventually(t, func() bool { return s.calls.Load() == 1 }, 2*time.Second, time.Millisecond)
	time.Sleep(50 * time.Millisecond) // the others are waiting behind the one in flight
	close(s.release)
	wg.Wait()

	assert.EqualValues(t, 1, s.calls.Load(), "one query served every scrape")
	for _, b := range bodies {
		assert.Contains(t, b, "assurance_order_sla_pending 1\n")
	}
}

func TestCollector_ResultIsReusedUntilTheTTLPasses(t *testing.T) {
	s := &countingStats{}
	now := time.Now()
	h := metrics.HandlerAt(s, func() time.Time { return now })

	_, body := scrapeAt(h)
	assert.Contains(t, body, "assurance_order_sla_pending 1\n")
	now = now.Add(metrics.StatsTTL - time.Millisecond)
	_, body = scrapeAt(h)
	assert.Contains(t, body, "assurance_order_sla_pending 1\n", "inside the bound the last value is served")
	assert.EqualValues(t, 1, s.calls.Load())

	now = now.Add(time.Millisecond)
	_, body = scrapeAt(h)
	assert.Contains(t, body, "assurance_order_sla_pending 2\n", "at the bound the stats are read again")
	assert.EqualValues(t, 2, s.calls.Load())
}

func TestCollector_AFailedReadIsReusedToo(t *testing.T) {
	s := &countingStats{err: errors.New("db down")}
	now := time.Now()
	h := metrics.HandlerAt(s, func() time.Time { return now })

	code, _ := scrapeAt(h)
	assert.Equal(t, http.StatusInternalServerError, code)
	code, _ = scrapeAt(h)
	assert.Equal(t, http.StatusInternalServerError, code)
	assert.EqualValues(t, 1, s.calls.Load(), "a down database is not queried per request")

	now = now.Add(metrics.StatsTTL)
	s.err = nil
	code, body := scrapeAt(h)
	assert.Equal(t, http.StatusOK, code, "recovers after the bound")
	assert.Contains(t, body, "assurance_order_sla_pending 2\n")
}
