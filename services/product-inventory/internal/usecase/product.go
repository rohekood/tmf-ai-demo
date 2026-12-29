// Package usecase implements the Product Inventory use cases.
package usecase

import (
	"context"
	"time"

	"github.com/google/uuid"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/product-inventory/internal/core/domain"
	"tmf/services/product-inventory/internal/core/ports"
)

// serviceName is the service as the erasure confirmation names it.
const serviceName = "product-inventory"

// Confirmations publishes the confirmation of an erase (erasure.ConfirmationPublisher).
type Confirmations interface {
	Publish(ctx context.Context, c erasure.Confirmation) error
}

type productUseCase struct {
	repo          ports.Repository
	keys          *erasure.Keys
	confirmations Confirmations
	now           func() time.Time
}

// NewProductUseCase returns the product use case over its repository. keys turn a customer id into
// the customer_ref of the confirmation, which goes out through confirmations.
func NewProductUseCase(repo ports.Repository, keys *erasure.Keys, confirmations Confirmations) ports.ProductUseCase {
	return &productUseCase{repo: repo, keys: keys, confirmations: confirmations, now: time.Now}
}

func (u *productUseCase) EraseCustomer(ctx context.Context, customerID string) error {
	res, err := u.repo.EraseCustomer(ctx, customerID)
	if err != nil {
		return err
	}
	outcome := erasure.OutcomeErased
	if res.Products == 0 {
		outcome = erasure.OutcomeNothingFound
	}
	c, err := erasure.NewConfirmation(u.keys, serviceName, customerID, outcome, u.now(), map[string]int64{
		"products": res.Products, "audit.logged_actions": res.AuditRows,
	})
	if err != nil {
		return err
	}
	return u.confirmations.Publish(confirmationContext(ctx), c)
}

// confirmationContext is the context the confirmation is published with: a fresh one holding only
// the correlation id. The consumer's context carries the inbound X-User-ID, user and Authorization,
// which in a self-service erase is the customer's own id, and the publisher copies them onto the
// message headers; the confirmation is pseudonymous and must not name the customer anywhere.
func confirmationContext(ctx context.Context) context.Context {
	out := context.Background()
	if id, ok := ctx.Value(rabbitmq.ContextKeyCorrelationID).(string); ok {
		out = context.WithValue(out, rabbitmq.ContextKeyCorrelationID, id)
	}
	return out
}

func (u *productUseCase) OrderCompleted(ctx context.Context, evt domain.OrderCompletedEvent) error {
	if err := evt.Validate(); err != nil {
		return err
	}
	products, err := domain.ProductsOf(evt, u.now())
	if err != nil {
		return err
	}
	return u.repo.CreateProducts(ctx, products)
}

func (u *productUseCase) TerminationRequested(ctx context.Context, evt domain.TerminationRequestedEvent) error {
	t, err := evt.Terminations()
	if err != nil {
		return err
	}
	return u.repo.TerminateProducts(ctx, t.CustomerID, t.ProductIDs, t.Date)
}

func (u *productUseCase) GetProduct(ctx context.Context, id string) (domain.Product, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Product{}, domain.ErrNotFound
	}
	return u.repo.GetProduct(ctx, id)
}

func (u *productUseCase) ListProducts(ctx context.Context, customerID string, offset, limit int) ([]domain.Product, int, error) {
	return u.repo.ListProducts(ctx, customerID, offset, limit)
}
