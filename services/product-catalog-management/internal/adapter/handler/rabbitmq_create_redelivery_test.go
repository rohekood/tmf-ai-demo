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
	// A validity period with nanosecond precision and a non-UTC offset: what a caller can send and
	// what Postgres (microseconds, timestamptz) does not round-trip as is.
	start := time.Date(2030, 1, 2, 3, 4, 5, 123456789, time.FixedZone("EET", 2*3600))
	end := start.Add(24 * time.Hour)
	validFor := domain.TimePeriod{StartDateTime: &start, EndDateTime: &end}

	cases := []struct {
		name string
		key  string
		body []byte
		rows func() int
	}{
		{"catalog", "cmd.catalog.catalog.create", marshal(domain.CatalogCreateEvent{Name: "Redelivered Catalog", ValidFor: validFor}),
			func() int { l, _ := catRepo.List(ctx, map[string]any{"name": "Redelivered Catalog"}); return len(l) }},
		{"category", "cmd.catalog.category.create", marshal(domain.CategoryCreateEvent{Name: "Redelivered Category", IsRoot: true, ValidFor: validFor}),
			func() int {
				l, _ := categoryRepo.List(ctx, map[string]any{"name": "Redelivered Category"})
				return len(l)
			}},
		{"specification", "cmd.catalog.specification.create", marshal(domain.ProductSpecificationCreateEvent{Name: "Redelivered Spec", ProductNumber: "RD-1", ValidFor: validFor,
			Characteristics: map[string]domain.ProductSpecCharacteristic{"speed": {}}}),
			func() int { l, _ := specRepo.List(ctx, map[string]any{"name": "Redelivered Spec"}); return len(l) }},
		{"offering", "cmd.catalog.offering.create", marshal(domain.ProductOfferingCreateEvent{
			Name: "Redelivered Offering", IsSellable: true, ValidFor: validFor,
			Attachments: []domain.Attachment{{Name: "pic", URL: "https://example.com/p.png", Type: "Picture"}},
			Prices:      []domain.ProductOfferingPrice{{PriceType: "recurring", Price: domain.Money{Value: 10, Unit: "USD"}}},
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
			assert.Equal(t, first, second, "the redelivery reply equals the first reply in shape (timestamps, nested lists, nil vs empty)")
			assert.Equal(t, 1, tc.rows(), "same delivery handled twice yields one row")
		})
	}
}

// publishCreates sends one create command per case on the same AMQP correlation id (so every
// command derives its id from the same message identity) and returns each reply by case name.
func publishCreates(t *testing.T, corrID string, cmds []createCmd) map[string]map[string]any {
	t.Helper()
	ch, err := rabbitConn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()

	replyQueue, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	msgs, err := ch.Consume(replyQueue.Name, "", true, false, false, false, nil)
	require.NoError(t, err)

	replies := map[string]map[string]any{}
	for _, c := range cmds {
		require.NoError(t, ch.Publish("catalog_events", c.key, false, false, amqp.Publishing{
			ContentType: "application/json", Body: c.body, ReplyTo: replyQueue.Name, CorrelationId: corrID,
		}))
		select {
		case m := <-msgs:
			var reply map[string]any
			require.NoError(t, json.Unmarshal(m.Body, &reply))
			replies[c.name] = reply
		case <-time.After(10 * time.Second):
			t.Fatalf("timeout waiting for the %s create reply", c.name)
		}
	}
	return replies
}

type createCmd struct {
	name, key string
	body      []byte
}

// The same correlation id on different create commands of this service (offering, category,
// specification, catalog) is not a redelivery of one create: each kind yields its own row and
// replies with its own entity under its own id, never the stored row of another kind.
func TestRabbitMQHandler_SameCorrelationIDAcrossKindsCreatesOneRowPerKind(t *testing.T) {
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
	cmds := []createCmd{
		{"offering", "cmd.catalog.offering.create", marshal(domain.ProductOfferingCreateEvent{
			Name: "Kind Safe Offering", IsSellable: true,
			Prices: []domain.ProductOfferingPrice{{PriceType: "recurring", Price: domain.Money{Value: 10, Unit: "USD"}}},
		})},
		{"category", "cmd.catalog.category.create", marshal(domain.CategoryCreateEvent{Name: "Kind Safe Category", IsRoot: true})},
		{"specification", "cmd.catalog.specification.create", marshal(domain.ProductSpecificationCreateEvent{Name: "Kind Safe Spec", ProductNumber: "KS-1"})},
		{"catalog", "cmd.catalog.catalog.create", marshal(domain.CatalogCreateEvent{Name: "Kind Safe Catalog"})},
	}

	replies := publishCreates(t, "one-correlation-id-for-all-kinds", cmds)

	names := map[string]string{"offering": "Kind Safe Offering", "category": "Kind Safe Category", "specification": "Kind Safe Spec", "catalog": "Kind Safe Catalog"}
	ids := map[any]string{}
	for kind, name := range names {
		reply := replies[kind]
		assert.Nil(t, reply["error"], "%s create must not be answered as a duplicate: %v", kind, reply)
		assert.Equal(t, name, reply["name"], "%s replies with its own entity, not another kind's row", kind)
		assert.NotEmpty(t, reply["id"])
		if other, clash := ids[reply["id"]]; clash {
			t.Errorf("%s and %s were given the same id %v", kind, other, reply["id"])
		}
		ids[reply["id"]] = kind
	}
	offs, _ := offeringRepo.List(ctx, map[string]any{"name": "Kind Safe Offering"})
	cats, _ := categoryRepo.List(ctx, map[string]any{"name": "Kind Safe Category"})
	specs, _ := specRepo.List(ctx, map[string]any{"name": "Kind Safe Spec"})
	catalogs, _ := catRepo.List(ctx, map[string]any{"name": "Kind Safe Catalog"})
	assert.Len(t, offs, 1)
	assert.Len(t, cats, 1)
	assert.Len(t, specs, 1)
	assert.Len(t, catalogs, 1)
}
