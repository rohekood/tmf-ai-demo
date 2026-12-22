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
)

func TestRabbitMQHandler_Catalog_CRUD(t *testing.T) {
	repo := repository.NewCatalogRepo(sharedDB)

	sharedPub, err := rabbitmq.NewPublisherWithConnection(rabbitConn)
	require.NoError(t, err)
	err = sharedPub.DeclareTopicExchange("catalog_events", true, false, false, false)
	require.NoError(t, err)

	pub := publisher.NewRabbitMQPublisher(sharedPub, "catalog_events")
	require.NoError(t, err)

	createUC := catalog.NewCreateCatalog(repo, pub, repository.NewTransactionManager(sharedDB))
	updateUC := catalog.NewUpdateCatalogUseCase(repo, pub, repository.NewTransactionManager(sharedDB))
	deleteUC := catalog.NewDeleteCatalogUseCase(repo, pub, repository.NewTransactionManager(sharedDB))
	getUC := catalog.NewGetCatalog(repo)
	listUC := catalog.NewListCatalogs(repo)

	h := handler.NewRabbitMQHandler(
		sharedPub,
		createUC, updateUC, deleteUC, listUC, getUC,
		nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil,
	)
	bindTestHandler(t, h)

	ch, err := rabbitConn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()

	cat := &domain.Catalog{Name: "Seed Catalog"}
	err = seed(t, func(ctx context.Context) error { return repo.Create(ctx, cat) })
	require.NoError(t, err)

	updateMsg := map[string]any{"id": cat.ID, "name": "Updated Catalog"}
	body, _ := json.Marshal(updateMsg)
	err = ch.Publish("catalog_events", "cmd.catalog.catalog.update", false, false,
		amqp.Publishing{ContentType: "application/json", Body: body})
	require.NoError(t, err)

	assert.Eventually(t, func() bool {
		c, _ := repo.Get(context.Background(), cat.ID)
		return c != nil && c.Name == "Updated Catalog"
	}, 10*time.Second, 100*time.Millisecond)

	replyQueue, _ := ch.QueueDeclare("", false, true, true, false, nil)
	msgs, _ := ch.Consume(replyQueue.Name, "", true, false, false, false, nil)

	getMsg := map[string]any{"id": cat.ID}
	body, _ = json.Marshal(getMsg)
	err = ch.Publish("catalog_events", "query.catalog.catalog.get", false, false,
		amqp.Publishing{ContentType: "application/json", Body: body, ReplyTo: replyQueue.Name, CorrelationId: "get-cat"})
	require.NoError(t, err)

	select {
	case msg := <-msgs:
		assert.Equal(t, "get-cat", msg.CorrelationId)
		var resp domain.Catalog
		_ = json.Unmarshal(msg.Body, &resp)
		assert.Equal(t, "Updated Catalog", resp.Name)
	case <-time.After(5 * time.Second):
		t.Fatal("Timeout waiting for GET reply")
	}

	err = ch.Publish("catalog_events", "query.catalog.catalog.list", false, false,
		amqp.Publishing{ContentType: "application/json", Body: []byte("{}"), ReplyTo: replyQueue.Name, CorrelationId: "list-cat"})
	require.NoError(t, err)

	select {
	case msg := <-msgs:
		assert.Equal(t, "list-cat", msg.CorrelationId)
		var resp []domain.Catalog
		_ = json.Unmarshal(msg.Body, &resp)
		assert.GreaterOrEqual(t, len(resp), 1)
	case <-time.After(5 * time.Second):
		t.Fatal("Timeout waiting for LIST reply")
	}

	deleteMsg := map[string]any{"id": cat.ID}
	body, _ = json.Marshal(deleteMsg)
	err = ch.Publish("catalog_events", "cmd.catalog.catalog.delete", false, false,
		amqp.Publishing{ContentType: "application/json", Body: body})
	require.NoError(t, err)

	assert.Eventually(t, func() bool {
		c, err := repo.Get(context.Background(), cat.ID)
		return c == nil && err != nil
	}, 10*time.Second, 100*time.Millisecond)
}

func TestRabbitMQHandler_Catalog_Errors(t *testing.T) {
	repo := repository.NewCatalogRepo(sharedDB)
	sharedPub, _ := rabbitmq.NewPublisherWithConnection(rabbitConn)
	_ = sharedPub.DeclareTopicExchange("catalog_events", true, false, false, false)
	pub := publisher.NewRabbitMQPublisher(sharedPub, "catalog_events")

	createUC := catalog.NewCreateCatalog(repo, pub, repository.NewTransactionManager(sharedDB))
	updateUC := catalog.NewUpdateCatalogUseCase(repo, pub, repository.NewTransactionManager(sharedDB))
	deleteUC := catalog.NewDeleteCatalogUseCase(repo, pub, repository.NewTransactionManager(sharedDB))
	getUC := catalog.NewGetCatalog(repo)
	listUC := catalog.NewListCatalogs(repo)

	h := handler.NewRabbitMQHandler(
		sharedPub,
		createUC, updateUC, deleteUC, listUC, getUC,
		nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil,
	)
	bindTestHandler(t, h)

	ch, _ := rabbitConn.Channel()
	defer func() { _ = ch.Close() }()

	_ = ch.Publish("catalog_events", "cmd.catalog.catalog.create", false, false, amqp.Publishing{Body: []byte("{invalid")})
	_ = ch.Publish("catalog_events", "cmd.catalog.catalog.update", false, false, amqp.Publishing{Body: []byte("{invalid")})
	_ = ch.Publish("catalog_events", "cmd.catalog.catalog.delete", false, false, amqp.Publishing{Body: []byte("{invalid")})
	_ = ch.Publish("catalog_events", "query.catalog.catalog.get", false, false, amqp.Publishing{Body: []byte("{invalid")})
	_ = ch.Publish("catalog_events", "query.catalog.catalog.list", false, false, amqp.Publishing{Body: []byte("{invalid")})

	_ = ch.Publish("catalog_events", "cmd.catalog.catalog.create", false, false, amqp.Publishing{Body: []byte("{}")})
	_ = ch.Publish("catalog_events", "cmd.catalog.catalog.update", false, false, amqp.Publishing{Body: []byte(`{"id":"non-existent"}`)})
	_ = ch.Publish("catalog_events", "cmd.catalog.catalog.delete", false, false, amqp.Publishing{Body: []byte(`{"id":"non-existent"}`)})
	_ = ch.Publish("catalog_events", "query.catalog.catalog.get", false, false, amqp.Publishing{Body: []byte(`{"id":"non-existent"}`)})

	time.Sleep(2 * time.Second)
}
