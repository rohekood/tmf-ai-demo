// Package usecase implements the Order Management use cases.
package usecase

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/core/domain"
	"tmf/services/order-management/internal/core/ports"
)

type orderUseCase struct {
	repo ports.Repository
	now  func() time.Time
}

// NewOrderUseCase returns the order use case over repo.
func NewOrderUseCase(repo ports.Repository) ports.OrderUseCase {
	return &orderUseCase{repo: repo, now: time.Now}
}

func (u *orderUseCase) CreateOrder(ctx context.Context, cmd domain.CreateCommand) error {
	if err := cmd.Validate(); err != nil {
		return err
	}
	order := domain.NewOrder(cmd, u.now())
	_, err := u.repo.CreateOrder(ctx, order, createdEvent)
	return err
}

// createdEvent is the reply POCV waits for: the command's sagaId echoed and the order's UUID.
func createdEvent(order domain.ProductOrder) domain.OutboxEvent {
	// Marshalling a map of strings cannot fail.
	payload, _ := json.Marshal(map[string]string{"sagaId": order.SagaID, "orderId": order.ID})
	return domain.OutboxEvent{
		ID: uuid.NewString(), Topic: rabbitmq.EvtOrderManagementCreated, Payload: payload,
		Status: domain.OutboxStatusPending, CreatedAt: time.Now().UTC(),
	}
}

func (u *orderUseCase) GetOrder(ctx context.Context, id string) (domain.ProductOrder, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.ProductOrder{}, domain.ErrNotFound
	}
	return u.repo.GetOrder(ctx, id)
}

func (u *orderUseCase) ListOrders(ctx context.Context, offset, limit int) ([]domain.ProductOrder, error) {
	return u.repo.ListOrders(ctx, offset, limit)
}
