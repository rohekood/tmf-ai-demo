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
