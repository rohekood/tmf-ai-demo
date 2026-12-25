package cache_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/recommendation/internal/adapter/cache"
	"tmf/services/recommendation/internal/core/domain"
)

type source struct {
	mu     sync.Mutex
	calls  int
	offers []domain.Offering
	err    error
}

func (s *source) Offerings(context.Context) ([]domain.Offering, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return s.offers, s.err
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func setup(ttl time.Duration) (*source, *clock, func() ([]domain.Offering, error), func()) {
	src := &source{offers: []domain.Offering{{ID: "a", Recurring: 1}}}
	clk := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	c := cache.NewCatalog(src, ttl, clk.now)
	read := func() ([]domain.Offering, error) { return c.Offerings(context.Background()) }
	inval := func() {
		if cc, ok := c.(*cache.Catalog); ok {
			cc.Invalidate()
		}
	}
	return src, clk, read, inval
}

func TestFreshReadIsServedFromTheCache(t *testing.T) {
	src, clk, read, _ := setup(time.Minute)
	for range 3 {
		got, err := read()
		require.NoError(t, err)
		assert.Equal(t, "a", got[0].ID)
		clk.t = clk.t.Add(10 * time.Second)
	}
	assert.Equal(t, 1, src.calls)
}

// Invalidation by age: after the ttl a catalog change is picked up.
func TestExpiredEntryIsReadAgainAndSeesChanges(t *testing.T) {
	src, clk, read, _ := setup(time.Minute)
	_, err := read()
	require.NoError(t, err)

	src.offers = []domain.Offering{{ID: "a", Recurring: 2}}
	clk.t = clk.t.Add(59 * time.Second)
	got, _ := read()
	assert.Equal(t, 1.0, got[0].Recurring, "still the cached price just before the ttl")

	clk.t = clk.t.Add(time.Second) // exactly ttl old: expired
	got, err = read()
	require.NoError(t, err)
	assert.Equal(t, 2.0, got[0].Recurring)
	assert.Equal(t, 2, src.calls)
}

func TestInvalidateDropsTheEntry(t *testing.T) {
	src, _, read, inval := setup(time.Minute)
	_, _ = read()
	src.offers = []domain.Offering{{ID: "b"}}
	inval()
	got, err := read()
	require.NoError(t, err)
	assert.Equal(t, "b", got[0].ID)
	assert.Equal(t, 2, src.calls)
}

func TestFailedReadIsNotCachedAndDropsTheStaleEntry(t *testing.T) {
	boom := errors.New("boom")
	src, clk, read, _ := setup(time.Minute)
	_, _ = read()
	clk.t = clk.t.Add(2 * time.Minute)
	src.err = boom
	_, err := read()
	assert.ErrorIs(t, err, boom)
	_, err = read() // an error is not remembered
	assert.ErrorIs(t, err, boom)
	assert.Equal(t, 3, src.calls)

	src.err = nil
	got, err := read()
	require.NoError(t, err)
	assert.Equal(t, "a", got[0].ID)
}

func TestCallersCannotChangeTheCachedSlice(t *testing.T) {
	_, _, read, _ := setup(time.Minute)
	first, _ := read()
	first[0].ID = "mutated"
	second, _ := read()
	assert.Equal(t, "a", second[0].ID)
	second[0].ID = "mutated-too"
	third, _ := read()
	assert.Equal(t, "a", third[0].ID)
}

func TestNonPositiveTTLDisablesTheCache(t *testing.T) {
	src, _, read, inval := setup(0)
	_, _ = read()
	_, _ = read()
	inval() // a no-op without a cache
	assert.Equal(t, 2, src.calls)
}

func TestConcurrentCallersShareOneRead(t *testing.T) {
	src, _, read, _ := setup(time.Minute)
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := read()
			assert.NoError(t, err)
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, src.calls)
}
