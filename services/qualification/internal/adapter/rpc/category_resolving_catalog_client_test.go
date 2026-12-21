package rpc_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"tmf/services/qualification/internal/adapter/rpc"
	"tmf/services/qualification/internal/core/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type stubCatalog struct{ mock.Mock }

func (s *stubCatalog) GetOffersByCategory(ctx context.Context, category string) ([]domain.EligibleCategory, error) {
	args := s.Called(ctx, category)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).([]domain.EligibleCategory), args.Error(1)
}

const categoryListJSON = `[{"id":"id-internet","name":"Internet"},{"id":"id-fiber","name":"Fiber"}]`

func TestCategoryResolvingCatalogClient(t *testing.T) {
	ctx := context.Background()
	offers := []domain.EligibleCategory{{ID: "o1", Name: "Fiber Internet 1000"}}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	setup := func() (*stubCatalog, *MockRPCRequester, *rpc.CategoryResolvingCatalogClient) {
		next, req := new(stubCatalog), new(MockRPCRequester)
		return next, req, rpc.NewCategoryResolvingCatalogClient(next, req, time.Minute, clock)
	}

	t.Run("resolves the name to its id and queries by id", func(t *testing.T) {
		next, req, c := setup()
		req.On("Request", mock.Anything, "query.catalog.category.list", mock.Anything).Return([]byte(categoryListJSON), nil).Once()
		next.On("GetOffersByCategory", ctx, "id-fiber").Return(offers, nil).Once()

		got, err := c.GetOffersByCategory(ctx, "Fiber")
		require.NoError(t, err)
		assert.Equal(t, offers, got)
		next.AssertExpectations(t)
	})

	t.Run("caches the list within the TTL and refreshes after it", func(t *testing.T) {
		next, req, c := setup()
		req.On("Request", mock.Anything, "query.catalog.category.list", mock.Anything).Return([]byte(categoryListJSON), nil).Twice()
		next.On("GetOffersByCategory", ctx, mock.Anything).Return(offers, nil)

		for _, name := range []string{"Fiber", "Internet"} {
			_, err := c.GetOffersByCategory(ctx, name)
			require.NoError(t, err)
		}
		req.AssertNumberOfCalls(t, "Request", 1)

		now = now.Add(2 * time.Minute)
		_, err := c.GetOffersByCategory(ctx, "Fiber")
		require.NoError(t, err)
		req.AssertNumberOfCalls(t, "Request", 2)
		next.AssertCalled(t, "GetOffersByCategory", ctx, "id-internet")
	})

	t.Run("an empty list is not cached for the TTL", func(t *testing.T) {
		next, req, c := setup()
		req.On("Request", mock.Anything, "query.catalog.category.list", mock.Anything).Return([]byte(`[]`), nil).Once()
		got, err := c.GetOffersByCategory(ctx, "Fiber")
		require.NoError(t, err)
		assert.Empty(t, got)

		now = now.Add(5 * time.Second) // past the miss rate limit, far inside the TTL
		req.On("Request", mock.Anything, "query.catalog.category.list", mock.Anything).Return([]byte(categoryListJSON), nil).Once()
		next.On("GetOffersByCategory", ctx, "id-fiber").Return(offers, nil).Once()
		got, err = c.GetOffersByCategory(ctx, "Fiber")
		require.NoError(t, err)
		assert.Equal(t, offers, got)
		req.AssertNumberOfCalls(t, "Request", 2)
	})

	t.Run("a miss refreshes the list once per rate-limit window", func(t *testing.T) {
		next, req, c := setup()
		req.On("Request", mock.Anything, "query.catalog.category.list", mock.Anything).Return([]byte(`[{"id":"id-internet","name":"Internet"}]`), nil).Once()
		next.On("GetOffersByCategory", ctx, "id-internet").Return(offers, nil)
		_, err := c.GetOffersByCategory(ctx, "Internet")
		require.NoError(t, err)

		// within the window a miss does not hit the RPC
		for i := 0; i < 3; i++ {
			got, err := c.GetOffersByCategory(ctx, "Fiber")
			require.NoError(t, err)
			assert.Empty(t, got)
		}
		req.AssertNumberOfCalls(t, "Request", 1)

		// after the window a miss refreshes, and finds the new category
		now = now.Add(5 * time.Second)
		req.On("Request", mock.Anything, "query.catalog.category.list", mock.Anything).Return([]byte(categoryListJSON), nil).Once()
		next.On("GetOffersByCategory", ctx, mock.Anything).Return(offers, nil)
		got, err := c.GetOffersByCategory(ctx, "Fiber")
		require.NoError(t, err)
		assert.Equal(t, offers, got)
		req.AssertNumberOfCalls(t, "Request", 2)

		// a known name inside the window is still a hit
		_, err = c.GetOffersByCategory(ctx, "Internet")
		require.NoError(t, err)
		req.AssertNumberOfCalls(t, "Request", 2)
	})

	t.Run("unknown name yields no offers without querying by category", func(t *testing.T) {
		next, req, c := setup()
		req.On("Request", mock.Anything, "query.catalog.category.list", mock.Anything).Return([]byte(categoryListJSON), nil).Once()

		got, err := c.GetOffersByCategory(ctx, "TV")
		require.NoError(t, err)
		assert.Empty(t, got)
		next.AssertNotCalled(t, "GetOffersByCategory", mock.Anything, mock.Anything)
	})

	t.Run("list failure is an error and is not cached", func(t *testing.T) {
		next, req, c := setup()
		req.On("Request", mock.Anything, "query.catalog.category.list", mock.Anything).Return(nil, errors.New("rpc down")).Once()
		_, err := c.GetOffersByCategory(ctx, "Fiber")
		require.ErrorContains(t, err, "rpc down")

		req.On("Request", mock.Anything, "query.catalog.category.list", mock.Anything).Return([]byte(categoryListJSON), nil).Once()
		next.On("GetOffersByCategory", ctx, "id-fiber").Return(offers, nil).Once()
		_, err = c.GetOffersByCategory(ctx, "Fiber")
		require.NoError(t, err)
	})

	t.Run("an undecodable list reply is an error", func(t *testing.T) {
		_, req, c := setup()
		req.On("Request", mock.Anything, "query.catalog.category.list", mock.Anything).Return([]byte(`{"error":"x"}`), nil).Once()
		_, err := c.GetOffersByCategory(ctx, "Fiber")
		require.ErrorContains(t, err, "decode category list")
	})

	t.Run("by_category errors pass through", func(t *testing.T) {
		next, req, c := setup()
		req.On("Request", mock.Anything, "query.catalog.category.list", mock.Anything).Return([]byte(categoryListJSON), nil).Once()
		next.On("GetOffersByCategory", ctx, "id-fiber").Return(nil, errors.New("boom")).Once()
		_, err := c.GetOffersByCategory(ctx, "Fiber")
		require.ErrorContains(t, err, "boom")
	})
}

// blockingRequester blocks every list RPC until release is closed and counts the calls.
type blockingRequester struct {
	started chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (b *blockingRequester) Request(ctx context.Context, _ string, _ any) ([]byte, error) {
	b.calls.Add(1)
	b.started <- struct{}{}
	<-b.release
	return []byte(categoryListJSON), nil
}

func TestCategoryResolvingCatalogClientConcurrency(t *testing.T) {
	ctx := context.Background()
	offers := []domain.EligibleCategory{{ID: "o1"}}
	clock := func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
	setup := func() (*blockingRequester, *rpc.CategoryResolvingCatalogClient) {
		next := new(stubCatalog)
		next.On("GetOffersByCategory", mock.Anything, "id-fiber").Return(offers, nil)
		req := &blockingRequester{started: make(chan struct{}, 8), release: make(chan struct{})}
		return req, rpc.NewCategoryResolvingCatalogClient(next, req, time.Minute, clock)
	}

	t.Run("concurrent callers share one list RPC", func(t *testing.T) {
		req, c := setup()
		const n = 20
		errs := make(chan error, n)
		for i := 0; i < n; i++ {
			go func() { _, err := c.GetOffersByCategory(ctx, "Fiber"); errs <- err }()
		}
		<-req.started // the single in-flight call is blocked; the other callers wait on it
		close(req.release)
		for i := 0; i < n; i++ {
			require.NoError(t, <-errs)
		}
		assert.EqualValues(t, 1, req.calls.Load())
	})

	t.Run("a cancelled caller returns promptly while the call is in flight", func(t *testing.T) {
		req, c := setup()
		first := make(chan error, 1)
		go func() { _, err := c.GetOffersByCategory(ctx, "Fiber"); first <- err }()
		<-req.started

		cctx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { _, err := c.GetOffersByCategory(cctx, "Fiber"); done <- err }()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)

		// the in-flight call is unaffected by the cancellation and still serves the first caller
		close(req.release)
		require.NoError(t, <-first)
		assert.EqualValues(t, 1, req.calls.Load())
	})
}

// A caller that missed the cache before an earlier flight stored its result starts a second
// flight; that flight must find the fresh list and skip the RPC. The scripted clock makes the
// caller's first cache check see a stale list and the flight's re-check a fresh one.
func TestCategoryResolvingCatalogClientSecondFlightHitsCache(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	script := []time.Time{t0} // the first refresh stamps fetchedAt = t0
	clock := func() time.Time {
		if len(script) == 0 {
			return t0
		}
		now := script[0]
		script = script[1:]
		return now
	}
	next := new(stubCatalog)
	next.On("GetOffersByCategory", mock.Anything, "id-fiber").Return([]domain.EligibleCategory{{ID: "o1"}}, nil)
	req := &blockingRequester{started: make(chan struct{}, 8), release: make(chan struct{})}
	close(req.release)
	c := rpc.NewCategoryResolvingCatalogClient(next, req, time.Minute, clock)

	_, err := c.GetOffersByCategory(ctx, "Fiber")
	require.NoError(t, err)
	assert.EqualValues(t, 1, req.calls.Load())

	script = []time.Time{t0.Add(2 * time.Hour), t0} // stale on the first check, fresh in the flight
	_, err = c.GetOffersByCategory(ctx, "Fiber")
	require.NoError(t, err)
	assert.EqualValues(t, 1, req.calls.Load())
}

// hangingRequester never answers: it returns only when the request context is done.
type hangingRequester struct {
	calls atomic.Int32
	hang  atomic.Bool
}

func (h *hangingRequester) Request(ctx context.Context, _ string, _ any) ([]byte, error) {
	h.calls.Add(1)
	if h.hang.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return []byte(categoryListJSON), nil
}

func TestCategoryResolvingCatalogClientListTimeout(t *testing.T) {
	ctx := context.Background()
	offers := []domain.EligibleCategory{{ID: "o1"}}
	clock := func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }
	next := new(stubCatalog)
	next.On("GetOffersByCategory", mock.Anything, "id-fiber").Return(offers, nil)
	req := &hangingRequester{}
	req.hang.Store(true)
	c := rpc.NewCategoryResolvingCatalogClient(next, req, time.Minute, clock, rpc.WithListTimeout(50*time.Millisecond))

	// a caller with no deadline of its own is released when the detached RPC times out
	_, err := c.GetOffersByCategory(ctx, "Fiber")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.EqualValues(t, 1, req.calls.Load())

	// the key is free again: a later call starts a new flight and succeeds
	req.hang.Store(false)
	got, err := c.GetOffersByCategory(ctx, "Fiber")
	require.NoError(t, err)
	assert.Equal(t, offers, got)
	assert.EqualValues(t, 2, req.calls.Load())
}
