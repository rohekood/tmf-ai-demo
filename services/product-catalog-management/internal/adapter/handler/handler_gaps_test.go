package handler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	"tmf/pkg/rabbitmq"
	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"
)

type listCatalogsFn func(context.Context, ports.ListCatalogsInput) ([]*domain.Catalog, error)

func (f listCatalogsFn) Execute(ctx context.Context, in ports.ListCatalogsInput) ([]*domain.Catalog, error) {
	return f(ctx, in)
}

type listCategoriesFn func(context.Context, ports.ListCategoriesInput) ([]*domain.Category, error)

func (f listCategoriesFn) Execute(ctx context.Context, in ports.ListCategoriesInput) ([]*domain.Category, error) {
	return f(ctx, in)
}

type listSpecsFn func(context.Context, ports.ListProductSpecificationsInput) ([]*domain.ProductSpecification, error)

func (f listSpecsFn) Execute(ctx context.Context, in ports.ListProductSpecificationsInput) ([]*domain.ProductSpecification, error) {
	return f(ctx, in)
}

type listOfferingsFn func(context.Context, ports.ListProductOfferingsInput) ([]*domain.ProductOffering, error)

func (f listOfferingsFn) Execute(ctx context.Context, in ports.ListProductOfferingsInput) ([]*domain.ProductOffering, error) {
	return f(ctx, in)
}

func replyCtx() context.Context {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "reply_queue")
	return context.WithValue(ctx, rabbitmq.ContextKeyAMQPCorrelationID, "corr-1")
}

func TestRabbitMQHandler_ListQueries_ReplyWithErrorWhenUseCaseFails(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name   string
		build  func(pub rabbitmq.Publisher) *RabbitMQHandler
		invoke func(h *RabbitMQHandler, ctx context.Context) error
	}{
		{
			name: "catalogs",
			build: func(pub rabbitmq.Publisher) *RabbitMQHandler {
				return &RabbitMQHandler{publisher: pub, listCatalogsUC: listCatalogsFn(func(context.Context, ports.ListCatalogsInput) ([]*domain.Catalog, error) { return nil, boom })}
			},
			invoke: func(h *RabbitMQHandler, ctx context.Context) error { return h.handleListCatalogs(ctx, nil) },
		},
		{
			name: "categories",
			build: func(pub rabbitmq.Publisher) *RabbitMQHandler {
				return &RabbitMQHandler{publisher: pub, listCategoriesUC: listCategoriesFn(func(context.Context, ports.ListCategoriesInput) ([]*domain.Category, error) { return nil, boom })}
			},
			invoke: func(h *RabbitMQHandler, ctx context.Context) error { return h.handleListCategories(ctx, nil) },
		},
		{
			name: "specifications",
			build: func(pub rabbitmq.Publisher) *RabbitMQHandler {
				return &RabbitMQHandler{publisher: pub, listProductSpecificationsUC: listSpecsFn(func(context.Context, ports.ListProductSpecificationsInput) ([]*domain.ProductSpecification, error) {
					return nil, boom
				})}
			},
			invoke: func(h *RabbitMQHandler, ctx context.Context) error {
				return h.handleListProductSpecifications(ctx, nil)
			},
		},
		{
			name: "offerings",
			build: func(pub rabbitmq.Publisher) *RabbitMQHandler {
				return &RabbitMQHandler{publisher: pub, listProductOfferingsUC: listOfferingsFn(func(context.Context, ports.ListProductOfferingsInput) ([]*domain.ProductOffering, error) {
					return nil, boom
				})}
			},
			invoke: func(h *RabbitMQHandler, ctx context.Context) error {
				return h.handleListProductOfferings(ctx, []byte(`{}`))
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pub := new(MockPublisher)
			ctx := replyCtx()
			pub.On("PublishToQueue", mock.Anything, "reply_queue", "corr-1", map[string]string{"error": "internal error", "code": "INTERNAL"}).Return(nil).Once()

			// A failing use case is reported to the caller, not turned into a redelivery.
			err := tc.invoke(tc.build(pub), ctx)

			assert.NoError(t, err)
			pub.AssertExpectations(t)
		})
	}
}

func TestRabbitMQHandler_ListProductOfferings_RejectsMalformedPayload(t *testing.T) {
	h := &RabbitMQHandler{publisher: new(MockPublisher)}

	err := h.handleListProductOfferings(replyCtx(), []byte(`{not json`))

	assert.ErrorContains(t, err, "unmarshal")
}

func TestRabbitMQHandler_Reply_PublishFailureIsSwallowed(t *testing.T) {
	pub := new(MockPublisher)
	pub.On("PublishToQueue", mock.Anything, "reply_queue", "corr-1", "payload").Return(errors.New("broker gone")).Once()
	h := &RabbitMQHandler{publisher: pub}

	assert.NotPanics(t, func() { h.reply(replyCtx(), "payload") })

	pub.AssertExpectations(t)
}

func TestRabbitMQHandler_BindHandlers_SubscribeFailures(t *testing.T) {
	h := &RabbitMQHandler{}

	t.Run("command consumer", func(t *testing.T) {
		cmd, query := new(MockConsumer), new(MockConsumer)
		cmd.On("Subscribe", "cmd.catalog.catalog.create", mock.Anything).Return(errors.New("nope")).Once()

		err := h.BindHandlers(cmd, query)

		assert.EqualError(t, err, "subscribe cmd.catalog.catalog.create: nope")
		query.AssertNotCalled(t, "Subscribe", mock.Anything, mock.Anything)
	})

	t.Run("query consumer", func(t *testing.T) {
		cmd, query := new(MockConsumer), new(MockConsumer)
		cmd.On("Subscribe", mock.Anything, mock.Anything).Return(nil)
		query.On("Subscribe", "query.catalog.catalog.list", mock.Anything).Return(errors.New("nope")).Once()

		err := h.BindHandlers(cmd, query)

		assert.EqualError(t, err, "subscribe query.catalog.catalog.list: nope")
		cmd.AssertNumberOfCalls(t, "Subscribe", 12)
	})
}

func newRPCHandler(repo *MockOfferingRepo, pub *MockPublisher) *CatalogRPCHandler {
	return NewCatalogRPCHandler(repo, pub, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestCatalogRPCHandler_HandleListOfferings(t *testing.T) {
	offerings := []*domain.ProductOffering{{ID: "o1", Name: "One"}}

	t.Run("replies with the offerings", func(t *testing.T) {
		repo, pub := new(MockOfferingRepo), new(MockPublisher)
		ctx := replyCtx()
		repo.On("List", ctx, map[string]any(nil)).Return(offerings, nil)
		pub.On("PublishToQueue", ctx, "reply_queue", "corr-1", offerings).Return(nil)

		assert.NoError(t, newRPCHandler(repo, pub).HandleListOfferings(ctx, nil))

		pub.AssertExpectations(t)
	})

	t.Run("replies with an error payload when the repository fails", func(t *testing.T) {
		repo, pub := new(MockOfferingRepo), new(MockPublisher)
		ctx := replyCtx()
		repo.On("List", ctx, map[string]any(nil)).Return(nil, errors.New("db down"))
		pub.On("PublishToQueue", ctx, "reply_queue", "corr-1", map[string]string{"error": "internal error", "code": "INTERNAL"}).Return(nil)

		assert.NoError(t, newRPCHandler(repo, pub).HandleListOfferings(ctx, nil))

		pub.AssertExpectations(t)
	})

	t.Run("fails without reply metadata", func(t *testing.T) {
		repo, pub := new(MockOfferingRepo), new(MockPublisher)
		repo.On("List", mock.Anything, map[string]any(nil)).Return(offerings, nil).Once()
		repo.On("List", mock.Anything, map[string]any(nil)).Return(nil, errors.New("db down")).Once()
		h := newRPCHandler(repo, pub)

		for range 2 {
			err := h.HandleListOfferings(context.Background(), nil)
			assert.EqualError(t, err, "missing replyTo or correlationId in context")
			assert.True(t, rabbitmq.IsPermanent(err), "an unanswerable request is dead-lettered, not retried")
		}
		pub.AssertNotCalled(t, "PublishToQueue", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})
}

func TestCatalogRPCHandler_HandleDispatch_RoutesByRoutingKey(t *testing.T) {
	t.Run("by_category", func(t *testing.T) {
		repo, pub := new(MockOfferingRepo), new(MockPublisher)
		ctx := context.WithValue(replyCtx(), rabbitmq.ContextKeyRoutingKey, "query.catalog.offering.by_category")
		repo.On("List", ctx, map[string]any{"category": "mobile"}).Return([]*domain.ProductOffering{{ID: "o1", Name: "One"}}, nil)
		pub.On("PublishToQueue", ctx, "reply_queue", "corr-1", mock.Anything).Return(nil)

		err := newRPCHandler(repo, pub).HandleDispatch(ctx, []byte(`{"category":"mobile"}`))

		assert.NoError(t, err)
		repo.AssertExpectations(t)
		pub.AssertExpectations(t)
	})

	t.Run("list", func(t *testing.T) {
		repo, pub := new(MockOfferingRepo), new(MockPublisher)
		ctx := context.WithValue(replyCtx(), rabbitmq.ContextKeyRoutingKey, "query.catalog.offering.list")
		repo.On("List", ctx, map[string]any(nil)).Return([]*domain.ProductOffering{}, nil)
		pub.On("PublishToQueue", ctx, "reply_queue", "corr-1", []*domain.ProductOffering{}).Return(nil)

		assert.NoError(t, newRPCHandler(repo, pub).HandleDispatch(ctx, nil))

		pub.AssertExpectations(t)
	})
}

func TestCatalogRPCHandler_ErrorClassification(t *testing.T) {
	t.Run("malformed JSON is permanent", func(t *testing.T) {
		err := newRPCHandler(new(MockOfferingRepo), new(MockPublisher)).HandleGetOffersByCategory(replyCtx(), []byte(`{`))
		assert.True(t, rabbitmq.IsPermanent(err))
	})
	t.Run("a repository failure stays retryable", func(t *testing.T) {
		repo := new(MockOfferingRepo)
		repo.On("List", mock.Anything, map[string]any{"category": "mobile"}).Return(nil, errors.New("connection reset"))

		err := newRPCHandler(repo, new(MockPublisher)).HandleGetOffersByCategory(replyCtx(), []byte(`{"category":"mobile"}`))

		assert.Error(t, err)
		assert.False(t, rabbitmq.IsPermanent(err), "a transient database error must be retried")
	})
}

// A payload that is not valid JSON never becomes valid on redelivery: every command and query
// handler must report it as permanent so it is dead-lettered at once.
func TestRabbitMQHandler_MalformedPayloadIsPermanent(t *testing.T) {
	h := &RabbitMQHandler{}
	for name, fn := range map[string]rabbitmq.ConsumerHandler{
		"create catalog":  h.handleCreateCatalog,
		"update catalog":  h.handleUpdateCatalog,
		"delete offering": h.handleDeleteProductOffering,
		"get catalog":     h.handleGetCatalog,
	} {
		err := fn(context.Background(), []byte(`{`))
		assert.Error(t, err, name)
		assert.True(t, rabbitmq.IsPermanent(err), name)
	}
}
