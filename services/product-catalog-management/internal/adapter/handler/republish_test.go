package handler

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"tmf/services/product-catalog-management/internal/core/ports"
)

type republishFn func(context.Context, ports.RepublishProductOfferingsInput) (ports.RepublishProductOfferingsResult, error)

func (f republishFn) Execute(ctx context.Context, in ports.RepublishProductOfferingsInput) (ports.RepublishProductOfferingsResult, error) {
	return f(ctx, in)
}

func TestBindHandlers_RepublishCommandIsBoundOnlyWhenEnabled(t *testing.T) {
	uc := republishFn(func(context.Context, ports.RepublishProductOfferingsInput) (ports.RepublishProductOfferingsResult, error) {
		return ports.RepublishProductOfferingsResult{}, nil
	})
	for _, enabled := range []bool{false, true} {
		cmd, query := new(MockConsumer), new(MockConsumer)
		cmd.On("Subscribe", mock.Anything, mock.Anything).Return(nil)
		query.On("Subscribe", mock.Anything, mock.Anything).Return(nil)
		h := &RabbitMQHandler{}
		if enabled {
			assert.Same(t, h, h.WithRepublishOfferings(uc))
		}

		require.NoError(t, h.BindHandlers(cmd, query))

		var bound bool
		for _, c := range cmd.Calls {
			bound = bound || c.Arguments.String(0) == "cmd.catalog.offering.republish"
		}
		assert.Equal(t, enabled, bound)
	}
}

func TestHandleRepublishProductOfferings(t *testing.T) {
	t.Run("passes the filter and replies with the count", func(t *testing.T) {
		pub := new(MockPublisher)
		var got ports.RepublishProductOfferingsInput
		h := &RabbitMQHandler{publisher: pub, republishOfferingsUC: republishFn(func(_ context.Context, in ports.RepublishProductOfferingsInput) (ports.RepublishProductOfferingsResult, error) {
			got = in
			return ports.RepublishProductOfferingsResult{Republished: 3}, nil
		})}
		pub.On("PublishToQueue", mock.Anything, "reply_queue", "corr-1", ports.RepublishProductOfferingsResult{Republished: 3}).Return(nil).Once()

		require.NoError(t, h.handleRepublishProductOfferings(replyCtx(), []byte(`{"usagePricesOnly":true}`)))

		assert.True(t, got.UsagePricesOnly)
		pub.AssertExpectations(t)
	})

	t.Run("an empty payload republishes everything", func(t *testing.T) {
		pub := new(MockPublisher)
		var got ports.RepublishProductOfferingsInput
		h := &RabbitMQHandler{publisher: pub, republishOfferingsUC: republishFn(func(_ context.Context, in ports.RepublishProductOfferingsInput) (ports.RepublishProductOfferingsResult, error) {
			got = in
			return ports.RepublishProductOfferingsResult{}, nil
		})}
		pub.On("PublishToQueue", mock.Anything, "reply_queue", "corr-1", mock.Anything).Return(nil).Once()

		require.NoError(t, h.handleRepublishProductOfferings(replyCtx(), nil))

		assert.False(t, got.UsagePricesOnly)
	})

	t.Run("a failure is replied, not redelivered", func(t *testing.T) {
		pub := new(MockPublisher)
		h := &RabbitMQHandler{publisher: pub, republishOfferingsUC: republishFn(func(context.Context, ports.RepublishProductOfferingsInput) (ports.RepublishProductOfferingsResult, error) {
			return ports.RepublishProductOfferingsResult{Republished: 1}, errors.New("boom")
		})}
		pub.On("PublishToQueue", mock.Anything, "reply_queue", "corr-1", map[string]string{"error": "internal error", "code": "INTERNAL"}).Return(nil).Once()

		require.NoError(t, h.handleRepublishProductOfferings(replyCtx(), []byte(`{}`)))

		pub.AssertExpectations(t)
	})

	t.Run("a malformed payload is rejected", func(t *testing.T) {
		h := &RabbitMQHandler{}

		assert.ErrorContains(t, h.handleRepublishProductOfferings(replyCtx(), []byte(`{nope`)), "unmarshal")
	})
}
