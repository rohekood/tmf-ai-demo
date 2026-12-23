package handler_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/product-catalog-management/internal/adapter/handler"
	"tmf/services/product-catalog-management/internal/adapter/publisher"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/usecase/catalog"
	"tmf/services/product-catalog-management/internal/usecase/category"
	"tmf/services/product-catalog-management/internal/usecase/offering"
	"tmf/services/product-catalog-management/internal/usecase/specification"
)

// publishTwice delivers the same message (same body, same AMQP correlation id and reply queue,
// which is what a broker redelivery looks like to the consumer) twice and returns both replies.
func publishTwice(t *testing.T, routingKey string, body []byte) (first, second map[string]any) {
	t.Helper()
	ch, err := rabbitConn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()

	replyQueue, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	msgs, err := ch.Consume(replyQueue.Name, "", true, false, false, false, nil)
	require.NoError(t, err)

	replies := make([]map[string]any, 0, 2)
	for range 2 {
		require.NoError(t, ch.Publish("catalog_events", routingKey, false, false, amqp.Publishing{
			ContentType: "application/json", Body: body, ReplyTo: replyQueue.Name, CorrelationId: "redelivered-" + routingKey,
		}))
		select {
		case m := <-msgs:
			var reply map[string]any
			require.NoError(t, json.Unmarshal(m.Body, &reply))
			replies = append(replies, reply)
		case <-time.After(10 * time.Second):
			t.Fatal("timeout waiting for the create reply")
		}
	}
	return replies[0], replies[1]
}

func TestRabbitMQHandler_CreateRedelivery_IsIdempotent(t *testing.T) {
	catRepo := repository.NewCatalogRepo(sharedDB)
	categoryRepo := repository.NewCategoryRepo(sharedDB)
	specRepo := repository.NewProductSpecificationRepo(sharedDB)
	offeringRepo := repository.NewProductOfferingRepo(sharedDB)
	tm := repository.NewTransactionManager(sharedDB)

	sharedPub, err := rabbitmq.NewPublisherWithConnection(rabbitConn)
	require.NoError(t, err)
	pub := publisher.NewRabbitMQPublisher(sharedPub, "catalog_events")

	h := handler.NewRabbitMQHandler(
		sharedPub,
		catalog.NewCreateCatalog(catRepo, pub, tm), nil, nil, catalog.NewListCatalogs(catRepo), nil,
		category.NewCreateCategory(categoryRepo, pub, tm), nil, nil, nil, nil,
		specification.NewCreateProductSpecification(specRepo, pub, tm), nil, nil, nil, nil,
		offering.NewCreateProductOffering(offeringRepo, specRepo, pub, tm), nil, nil, nil, nil,
	)
	bindTestHandler(t, h)

	marshal := func(v any) []byte {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		return b
	}
	ctx := context.Background()

	cases := []struct {
		name string
		key  string
		body []byte
		rows func() int
	}{
		{"catalog", "cmd.catalog.catalog.create", marshal(domain.CatalogCreateEvent{Name: "Redelivered Catalog"}),
			func() int { l, _ := catRepo.List(ctx, map[string]any{"name": "Redelivered Catalog"}); return len(l) }},
		{"category", "cmd.catalog.category.create", marshal(domain.CategoryCreateEvent{Name: "Redelivered Category", IsRoot: true}),
			func() int {
				l, _ := categoryRepo.List(ctx, map[string]any{"name": "Redelivered Category"})
				return len(l)
			}},
		{"specification", "cmd.catalog.specification.create", marshal(domain.ProductSpecificationCreateEvent{Name: "Redelivered Spec", ProductNumber: "RD-1"}),
			func() int { l, _ := specRepo.List(ctx, map[string]any{"name": "Redelivered Spec"}); return len(l) }},
		{"offering", "cmd.catalog.offering.create", marshal(domain.ProductOfferingCreateEvent{
			Name: "Redelivered Offering", IsSellable: true,
			Prices: []domain.ProductOfferingPrice{{PriceType: "recurring", Price: domain.Money{Value: 10, Unit: "USD"}}},
		}), func() int {
			l, _ := offeringRepo.List(ctx, map[string]any{"name": "Redelivered Offering"})
			return len(l)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			first, second := publishTwice(t, tc.key, tc.body)
			assert.NotEmpty(t, first["id"], "first delivery replies with the created entity: %v", first)
			assert.Nil(t, first["error"])
			assert.Equal(t, first["id"], second["id"], "the redelivery replies with the same success, not a conflict: %v", second)
			assert.Equal(t, 1, tc.rows(), "same delivery handled twice yields one row")
		})
	}
}
