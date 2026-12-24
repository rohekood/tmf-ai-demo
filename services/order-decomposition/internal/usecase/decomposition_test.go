package usecase_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/order-decomposition/internal/core/domain"
	"tmf/services/order-decomposition/internal/usecase"
)

type fakeRepo struct {
	saved  []domain.Decomposition
	events []*domain.OutboxEvent
	stored bool
	err    error
}

func (f *fakeRepo) SaveDecomposition(_ context.Context, d domain.Decomposition, evt *domain.OutboxEvent) (bool, error) {
	f.saved = append(f.saved, d)
	f.events = append(f.events, evt)
	return f.stored, f.err
}

func (f *fakeRepo) PruneOutbox(context.Context, time.Time) (int64, error) { return 0, nil }

func evt(items string) domain.OrderCompletedEvent {
	return domain.OrderCompletedEvent{SagaID: "saga", OrderID: uuid.NewString(), CustomerID: "c", Items: []byte(items)}
}

func TestOrderCompleted_QueuesTheServiceOrderCommand(t *testing.T) {
	repo := &fakeRepo{stored: true}
	uc := usecase.NewDecompositionUseCase(repo, domain.DefaultRules())
	e := evt(`[{"id":"1","offeringId":"PO_FIBER_1G_BUNDLE"}]`)

	require.NoError(t, uc.OrderCompleted(context.Background(), e))

	require.Len(t, repo.saved, 1)
	out := repo.events[0]
	require.NotNil(t, out)
	assert.Equal(t, "cmd.service.order.create", out.Topic)
	assert.Equal(t, domain.OutboxStatusPending, out.Status)
	assert.NotEmpty(t, out.ID)
	var payload domain.ServiceOrder
	require.NoError(t, json.Unmarshal(out.Payload, &payload))
	assert.Equal(t, repo.saved[0].ServiceOrder, payload)
	assert.Equal(t, e.OrderID, payload.OrderID)
}

func TestOrderCompleted_NothingToDecomposeQueuesNoCommand(t *testing.T) {
	repo := &fakeRepo{stored: true}
	uc := usecase.NewDecompositionUseCase(repo, domain.DefaultRules())

	require.NoError(t, uc.OrderCompleted(context.Background(), evt(`[{"id":"1","offeringId":"PO_WIFI6_ROUTER"}]`)))

	require.Len(t, repo.saved, 1, "the decomposition is stored for the redelivery check")
	assert.Nil(t, repo.events[0])
	assert.Equal(t, []string{"1"}, repo.saved[0].UnmappedItems)
}

func TestOrderCompleted_RedeliveryIsNotAnError(t *testing.T) {
	repo := &fakeRepo{stored: false}
	uc := usecase.NewDecompositionUseCase(repo, domain.DefaultRules())

	require.NoError(t, uc.OrderCompleted(context.Background(), evt(`[]`)))
}

func TestOrderCompleted_Errors(t *testing.T) {
	uc := usecase.NewDecompositionUseCase(&fakeRepo{}, domain.DefaultRules())

	err := uc.OrderCompleted(context.Background(), domain.OrderCompletedEvent{OrderID: "x"})
	assert.ErrorIs(t, err, domain.ErrInvalidEvent)

	err = uc.OrderCompleted(context.Background(), evt(`"items"`))
	assert.ErrorIs(t, err, domain.ErrInvalidEvent)

	boom := errors.New("db down")
	uc = usecase.NewDecompositionUseCase(&fakeRepo{err: boom}, domain.DefaultRules())
	assert.ErrorIs(t, uc.OrderCompleted(context.Background(), evt(`[]`)), boom)
}
