package rpc_test

import (
	"context"
	"errors"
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
		req.On("Request", ctx, "query.catalog.category.list", mock.Anything).Return([]byte(categoryListJSON), nil).Once()
		next.On("GetOffersByCategory", ctx, "id-fiber").Return(offers, nil).Once()

		got, err := c.GetOffersByCategory(ctx, "Fiber")
		require.NoError(t, err)
		assert.Equal(t, offers, got)
		next.AssertExpectations(t)
	})

	t.Run("caches the list within the TTL and refreshes after it", func(t *testing.T) {
		next, req, c := setup()
		req.On("Request", ctx, "query.catalog.category.list", mock.Anything).Return([]byte(categoryListJSON), nil).Twice()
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

	t.Run("unknown name yields no offers without querying by category", func(t *testing.T) {
		next, req, c := setup()
		req.On("Request", ctx, "query.catalog.category.list", mock.Anything).Return([]byte(categoryListJSON), nil).Once()

		got, err := c.GetOffersByCategory(ctx, "TV")
		require.NoError(t, err)
		assert.Empty(t, got)
		next.AssertNotCalled(t, "GetOffersByCategory", mock.Anything, mock.Anything)
	})

	t.Run("list failure is an error and is not cached", func(t *testing.T) {
		next, req, c := setup()
		req.On("Request", ctx, "query.catalog.category.list", mock.Anything).Return(nil, errors.New("rpc down")).Once()
		_, err := c.GetOffersByCategory(ctx, "Fiber")
		require.ErrorContains(t, err, "rpc down")

		req.On("Request", ctx, "query.catalog.category.list", mock.Anything).Return([]byte(categoryListJSON), nil).Once()
		next.On("GetOffersByCategory", ctx, "id-fiber").Return(offers, nil).Once()
		_, err = c.GetOffersByCategory(ctx, "Fiber")
		require.NoError(t, err)
	})

	t.Run("an undecodable list reply is an error", func(t *testing.T) {
		_, req, c := setup()
		req.On("Request", ctx, "query.catalog.category.list", mock.Anything).Return([]byte(`{"error":"x"}`), nil).Once()
		_, err := c.GetOffersByCategory(ctx, "Fiber")
		require.ErrorContains(t, err, "decode category list")
	})

	t.Run("by_category errors pass through", func(t *testing.T) {
		next, req, c := setup()
		req.On("Request", ctx, "query.catalog.category.list", mock.Anything).Return([]byte(categoryListJSON), nil).Once()
		next.On("GetOffersByCategory", ctx, "id-fiber").Return(nil, errors.New("boom")).Once()
		_, err := c.GetOffersByCategory(ctx, "Fiber")
		require.ErrorContains(t, err, "boom")
	})
}
