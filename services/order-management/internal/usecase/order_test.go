package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/core/domain"
)

type fakeRepo struct {
	created   []domain.ProductOrder
	events    []domain.OutboxEvent
	createErr error
	orders    []domain.ProductOrder
	getErr    error
	listErr   error
	gotID     string

	cancelErr    error
	cancelledIDs []string
	cancelledAt  []time.Time
	result       string
	answers      []domain.OutboxEvent
}

func (f *fakeRepo) CancelOrder(_ context.Context, id string, at time.Time, answer func(string) domain.OutboxEvent) error {
	if f.cancelErr != nil {
		return f.cancelErr
	}
	f.cancelledIDs = append(f.cancelledIDs, id)
	f.cancelledAt = append(f.cancelledAt, at)
	f.answers = append(f.answers, answer(f.result))
	return nil
}

func (f *fakeRepo) CreateOrder(_ context.Context, o domain.ProductOrder, created func(domain.ProductOrder) domain.OutboxEvent) (domain.ProductOrder, error) {
	if f.createErr != nil {
		return domain.ProductOrder{}, f.createErr
	}
	f.created = append(f.created, o)
	f.events = append(f.events, created(o))
	return o, nil
}

func (f *fakeRepo) GetOrder(_ context.Context, id string) (domain.ProductOrder, error) {
	f.gotID = id
	if f.getErr != nil {
		return domain.ProductOrder{}, f.getErr
	}
	return domain.ProductOrder{ID: id}, nil
}

func (f *fakeRepo) PruneOutbox(context.Context, time.Time) (int64, error) { return 0, nil }

func (f *fakeRepo) ListOrders(context.Context, int, int) ([]domain.ProductOrder, error) {
	return f.orders, f.listErr
}

func TestCreateOrder_StoresAnAcknowledgedOrderAndRepliesWithSagaAndOrderId(t *testing.T) {
	repo := &fakeRepo{}
	uc := NewOrderUseCase(repo)
	sagaID := uuid.NewString()

	err := uc.CreateOrder(context.Background(), domain.CreateCommand{SagaID: sagaID, CartID: "c1", Cart: []byte(`{}`)})

	require.NoError(t, err)
	require.Len(t, repo.created, 1)
	order := repo.created[0]
	assert.Equal(t, domain.StateAcknowledged, order.State)
	require.Len(t, repo.events, 1)
	evt := repo.events[0]
	assert.Equal(t, rabbitmq.EvtOrderManagementCreated, evt.Topic)
	assert.Equal(t, domain.OutboxStatusPending, evt.Status)
	var body struct {
		SagaID  string `json:"sagaId"`
		OrderID string `json:"orderId"`
	}
	require.NoError(t, json.Unmarshal(evt.Payload, &body))
	assert.Equal(t, sagaID, body.SagaID, "the command's sagaId is echoed")
	assert.Equal(t, order.ID, body.OrderID)
	_, err = uuid.Parse(body.OrderID)
	assert.NoError(t, err, "orderId is a UUID")
}

func TestCreateOrder_RejectsAnInvalidSagaIdWithoutStoring(t *testing.T) {
	repo := &fakeRepo{}

	err := NewOrderUseCase(repo).CreateOrder(context.Background(), domain.CreateCommand{SagaID: "SAGA_1"})

	require.ErrorIs(t, err, domain.ErrInvalidCommand)
	assert.Empty(t, repo.created)
}

func TestCreateOrder_ReturnsRepositoryFailures(t *testing.T) {
	boom := errors.New("db down")

	err := NewOrderUseCase(&fakeRepo{createErr: boom}).CreateOrder(context.Background(), domain.CreateCommand{SagaID: uuid.NewString()})

	assert.ErrorIs(t, err, boom)
}

func TestCreateOrder_UsesItsClock(t *testing.T) {
	repo := &fakeRepo{}
	uc := &orderUseCase{repo: repo, now: func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }}

	require.NoError(t, uc.CreateOrder(context.Background(), domain.CreateCommand{SagaID: uuid.NewString()}))

	assert.Equal(t, 2026, repo.created[0].CreatedAt.Year())
	assert.Equal(t, time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), repo.events[0].CreatedAt, "the reply is stamped by the same clock")
}

func TestCancelOrder_StampsTheAnswerWithItsClock(t *testing.T) {
	repo := &fakeRepo{result: domain.CancelResultCancelled}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	uc := &orderUseCase{repo: repo, now: func() time.Time { return at }}

	require.NoError(t, uc.CancelOrder(context.Background(), domain.CancelCommand{SagaID: uuid.NewString(), OrderID: uuid.NewString()}))

	assert.Equal(t, at, repo.answers[0].CreatedAt)
	assert.Equal(t, at, repo.cancelledAt[0], "the order is stamped by the same clock")
}

func TestGetOrder_NonUUIDIdIsNotFoundWithoutAQuery(t *testing.T) {
	repo := &fakeRepo{}
	uc := NewOrderUseCase(repo)

	_, err := uc.GetOrder(context.Background(), "nope")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	assert.Empty(t, repo.gotID)

	id := uuid.NewString()
	o, err := uc.GetOrder(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, id, o.ID)
}

func TestListOrders_PassesThrough(t *testing.T) {
	repo := &fakeRepo{orders: []domain.ProductOrder{{ID: "a"}}}
	got, err := NewOrderUseCase(repo).ListOrders(context.Background(), 0, 10)
	require.NoError(t, err)
	assert.Len(t, got, 1)
}

func TestCancelOrder_AnswersWithTheCommandsIdsAndTheResult(t *testing.T) {
	for _, result := range []string{domain.CancelResultCancelled, domain.CancelResultAlreadyCancelled, domain.CancelResultNotFound} {
		repo := &fakeRepo{result: result}
		sagaID, orderID := uuid.NewString(), uuid.NewString()

		err := NewOrderUseCase(repo).CancelOrder(context.Background(), domain.CancelCommand{SagaID: sagaID, OrderID: orderID, Reason: "SagaTimedOut"})

		require.NoError(t, err)
		assert.Equal(t, []string{orderID}, repo.cancelledIDs)
		require.Len(t, repo.answers, 1)
		assert.Equal(t, rabbitmq.EvtOrderManagementCancelled, repo.answers[0].Topic)
		assert.Equal(t, domain.OutboxStatusPending, repo.answers[0].Status)
		assert.JSONEq(t, `{"sagaId":"`+sagaID+`","orderId":"`+orderID+`","result":"`+result+`"}`, string(repo.answers[0].Payload))
	}
}

func TestCancelOrder_ANonUUIDOrderIdIsLookedUpAsTheNilUUIDAndEchoedInTheAnswer(t *testing.T) {
	repo := &fakeRepo{result: domain.CancelResultNotFound}
	sagaID := uuid.NewString()

	err := NewOrderUseCase(repo).CancelOrder(context.Background(), domain.CancelCommand{SagaID: sagaID, OrderID: "nope"})

	require.NoError(t, err)
	assert.Equal(t, []string{uuid.Nil.String()}, repo.cancelledIDs)
	assert.JSONEq(t, `{"sagaId":"`+sagaID+`","orderId":"nope","result":"not_found"}`, string(repo.answers[0].Payload))
}

func TestCancelOrder_RejectsAnInvalidSagaIdWithoutAnAnswer(t *testing.T) {
	repo := &fakeRepo{}

	err := NewOrderUseCase(repo).CancelOrder(context.Background(), domain.CancelCommand{SagaID: "SAGA_1", OrderID: uuid.NewString()})

	require.ErrorIs(t, err, domain.ErrInvalidCommand)
	assert.Empty(t, repo.answers)
}

func TestCancelOrder_ReturnsRepositoryFailures(t *testing.T) {
	boom := errors.New("db down")

	err := NewOrderUseCase(&fakeRepo{cancelErr: boom}).CancelOrder(context.Background(), domain.CancelCommand{SagaID: uuid.NewString(), OrderID: uuid.NewString()})

	assert.ErrorIs(t, err, boom)
}
