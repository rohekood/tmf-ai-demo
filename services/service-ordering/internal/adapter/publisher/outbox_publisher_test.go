package publisher_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/service-ordering/internal/adapter/publisher"
	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/usecase"
)

var now = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)

type flow struct {
	db *gorm.DB
	uc *usecase.Service
}

func newFlow(t *testing.T) flow {
	t.Helper()
	db := newDB(t)
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), publisher.NewOutboxPublisher(),
		usecase.WithClock(func() time.Time { return now }))
	return flow{db: db, uc: uc}
}

func (f flow) outbox(t *testing.T) []repository.OutboxEventModel {
	t.Helper()
	var rows []repository.OutboxEventModel
	require.NoError(t, f.db.Order("created_at, id").Find(&rows).Error)
	return rows
}

// userCtx is a request context as the HTTP middleware builds it.
func userCtx() context.Context {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	return context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-1")
}

func request(external string) domain.OrderRequest {
	return domain.OrderRequest{
		ExternalID: external, OrderID: external, SagaID: "saga-1", CustomerID: "cust-1",
		Items: []domain.ItemRequest{
			{
				ID: "i1.1", ProductOrderItemID: "i1", OfferingID: "PO_FIBER", SpecificationID: "CFS_HSI",
				SpecificationType: "CustomerFacingServiceSpecification",
				Characteristics:   []domain.Characteristic{{Name: "ProfileID", Value: "PROFILE_1G_GOLD"}},
				Relationships:     []domain.Relationship{{Type: "reliesOn", ItemID: "i1.2"}},
			},
			{ID: "i1.2", ProductOrderItemID: "i1", SpecificationID: "RFS_GPON"},
		},
	}
}

func TestEveryStateChangeWritesOneOutboxRowWithTheUserAndCorrelation(t *testing.T) {
	f := newFlow(t)
	ctx := userCtx()

	o, created, err := f.uc.CreateOrder(ctx, request("po-1"))
	require.NoError(t, err)
	require.True(t, created)
	rows := f.outbox(t)
	require.Len(t, rows, 1)
	assert.Equal(t, domain.EvtServiceOrderStateChanged, rows[0].RoutingKey)
	assert.Equal(t, repository.StatusPending, rows[0].Status)
	assert.JSONEq(t, `{"X-User-ID":"alice","X-Correlation-ID":"corr-1"}`, string(rows[0].Headers))
	assert.JSONEq(t, `{"serviceOrder":{"id":"`+o.ID+`","externalId":"po-1","orderId":"po-1","sagaId":"saga-1","customerId":"cust-1",
		"state":"acknowledged","orderDate":"2026-12-28T09:00:00Z","serviceOrderItem":[
		{"id":"i1.1","action":"add","state":"acknowledged","productOrderItemId":"i1","service":{"serviceSpecification":{"id":"CFS_HSI","@referredType":"CustomerFacingServiceSpecification"}}},
		{"id":"i1.2","action":"add","state":"acknowledged","productOrderItemId":"i1","service":{"serviceSpecification":{"id":"RFS_GPON"}}}]}}`, string(rows[0].Payload))

	_, created, err = f.uc.CreateOrder(ctx, request("po-1"))
	require.NoError(t, err)
	assert.False(t, created)
	require.Len(t, f.outbox(t), 1, "a repeated command records no event")

	_, err = f.uc.Transition(ctx, domain.TransitionRequest{Order: domain.OrderRef{ID: o.ID}, To: domain.StateInProgress})
	require.NoError(t, err)
	_, err = f.uc.Transition(ctx, domain.TransitionRequest{Order: domain.OrderRef{ID: o.ID}, To: domain.StateInProgress})
	require.NoError(t, err)
	_, err = f.uc.Transition(ctx, domain.TransitionRequest{Order: domain.OrderRef{ExternalID: "po-1"}, To: domain.StateFailed, Reason: "no capacity"})
	require.NoError(t, err)

	rows = f.outbox(t)
	require.Len(t, rows, 3, "the repeated inProgress request recorded nothing")
	assert.JSONEq(t, `{"serviceOrder":{"id":"`+o.ID+`","externalId":"po-1","orderId":"po-1","sagaId":"saga-1","customerId":"cust-1",
		"state":"inProgress","previousState":"acknowledged","orderDate":"2026-12-28T09:00:00Z","startDate":"2026-12-28T09:00:00Z","serviceOrderItem":[
		{"id":"i1.1","action":"add","state":"inProgress","productOrderItemId":"i1","service":{"serviceSpecification":{"id":"CFS_HSI","@referredType":"CustomerFacingServiceSpecification"}}},
		{"id":"i1.2","action":"add","state":"inProgress","productOrderItemId":"i1","service":{"serviceSpecification":{"id":"RFS_GPON"}}}]}}`, string(rows[1].Payload))
	assert.JSONEq(t, `{"serviceOrder":{"id":"`+o.ID+`","externalId":"po-1","orderId":"po-1","sagaId":"saga-1","customerId":"cust-1",
		"state":"failed","previousState":"inProgress","reason":"no capacity","orderDate":"2026-12-28T09:00:00Z","startDate":"2026-12-28T09:00:00Z","serviceOrderItem":[
		{"id":"i1.1","action":"add","state":"failed","productOrderItemId":"i1","service":{"serviceSpecification":{"id":"CFS_HSI","@referredType":"CustomerFacingServiceSpecification"}}},
		{"id":"i1.2","action":"add","state":"failed","productOrderItemId":"i1","service":{"serviceSpecification":{"id":"RFS_GPON"}}}]}}`, string(rows[2].Payload))
}

func TestCompletedAndCancelledEventsCarryTheirDates(t *testing.T) {
	f := newFlow(t)
	done, _, err := f.uc.CreateOrder(context.Background(), request("po-done"))
	require.NoError(t, err)
	gone, _, err := f.uc.CreateOrder(context.Background(), request("po-gone"))
	require.NoError(t, err)

	for _, to := range []string{domain.StateInProgress, domain.StateCompleted} {
		_, err = f.uc.Transition(context.Background(), domain.TransitionRequest{Order: domain.OrderRef{ID: done.ID}, To: to})
		require.NoError(t, err)
	}
	_, err = f.uc.Transition(context.Background(), domain.TransitionRequest{Order: domain.OrderRef{ID: gone.ID}, To: domain.StateCancelled, Reason: "moved"})
	require.NoError(t, err)

	var completed, cancelled int64
	require.NoError(t, f.db.Table("outbox_events").Where("payload->'serviceOrder'->>'state' = 'completed' AND payload->'serviceOrder'->>'completionDate' = '2026-12-28T09:00:00Z'").Count(&completed).Error)
	require.NoError(t, f.db.Table("outbox_events").Where("payload->'serviceOrder'->>'state' = 'cancelled' AND payload->'serviceOrder'->>'cancellationDate' = '2026-12-28T09:00:00Z' AND payload->'serviceOrder'->>'cancellationReason' = 'moved'").Count(&cancelled).Error)
	assert.EqualValues(t, 1, completed)
	assert.EqualValues(t, 1, cancelled)
}

func TestAnEventWithoutAUserOrCorrelationStoresEmptyHeaders(t *testing.T) {
	f := newFlow(t)
	_, _, err := f.uc.CreateOrder(context.Background(), request("po-1"))
	require.NoError(t, err)

	rows := f.outbox(t)
	require.Len(t, rows, 1)
	assert.JSONEq(t, `{}`, string(rows[0].Headers))
}

func TestPublishNeedsATransaction(t *testing.T) {
	err := publisher.NewOutboxPublisher().PublishStateChanged(context.Background(), domain.NewOrder(request("po-1"), now), "")
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
}

func TestAnEventThatCannotBeWrittenRollsTheStateChangeBack(t *testing.T) {
	f := newFlow(t)
	require.NoError(t, f.db.Exec("ALTER TABLE outbox_events ADD CONSTRAINT never CHECK (false) NOT VALID").Error)

	_, _, err := f.uc.CreateOrder(context.Background(), request("po-1"))

	require.Error(t, err)
	var n int64
	require.NoError(t, f.db.Table("service_orders").Count(&n).Error)
	assert.Zero(t, n, "no order without its event")
}

// The acknowledged event of an order no item of which needs a pool resource says nothingToFulfil,
// and only that one: the event of an order that starts fulfilment does not.
func TestTheAcknowledgedEventOfAnOrderWithNoResourceItemSaysNothingToFulfil(t *testing.T) {
	db := newDB(t)
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), publisher.NewOutboxPublisher(),
		usecase.WithClock(func() time.Time { return now }), usecase.WithResourceAllocation(true))
	f := flow{db: db, uc: uc}
	idle := domain.OrderRequest{ExternalID: "po-idle", OrderID: "po-idle", Items: []domain.ItemRequest{
		{ID: "i1.1", SpecificationID: "CFS_HSI", SpecificationType: "CustomerFacingServiceSpecification"}}}
	_, _, err := uc.CreateOrder(context.Background(), idle)
	require.NoError(t, err)
	_, _, err = uc.CreateOrder(context.Background(), request("po-busy"))
	require.NoError(t, err)

	var idleFlag, busyFlag int64
	require.NoError(t, f.db.Table("outbox_events").Where("payload->'serviceOrder'->>'externalId' = 'po-idle' AND payload->'serviceOrder'->>'nothingToFulfil' = 'true' AND payload->'serviceOrder'->>'state' = 'acknowledged'").Count(&idleFlag).Error)
	require.NoError(t, f.db.Table("outbox_events").Where("payload->'serviceOrder'->>'externalId' = 'po-busy' AND payload->'serviceOrder' ? 'nothingToFulfil'").Count(&busyFlag).Error)
	assert.EqualValues(t, 1, idleFlag)
	assert.Zero(t, busyFlag)
}
