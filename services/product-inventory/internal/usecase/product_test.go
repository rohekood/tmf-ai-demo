package usecase

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/product-inventory/internal/core/domain"
)

type fakeRepo struct {
	created  []domain.Product
	calls    int
	createEr error
	product  domain.Product
	getErr   error
	list     []domain.Product
	listArgs [3]any
}

func (f *fakeRepo) CreateProducts(_ context.Context, p []domain.Product) error {
	f.calls++
	f.created = append(f.created, p...)
	return f.createEr
}
func (f *fakeRepo) GetProduct(context.Context, string) (domain.Product, error) {
	return f.product, f.getErr
}
func (f *fakeRepo) ListProducts(_ context.Context, c string, o, l int) ([]domain.Product, error) {
	f.listArgs = [3]any{c, o, l}
	return f.list, f.getErr
}

type fakeOrders struct {
	order domain.Order
	err   error
	asked string
}

func (f *fakeOrders) GetOrder(_ context.Context, id string) (domain.Order, error) {
	f.asked = id
	return f.order, f.err
}

var fixed = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func newUC(repo *fakeRepo, orders *fakeOrders) *productUseCase {
	return &productUseCase{repo: repo, orders: orders, now: func() time.Time { return fixed }}
}

func completed(orderID string) domain.OrderCompletedEvent {
	return domain.OrderCompletedEvent{SagaID: uuid.NewString(), OrderID: orderID, Status: domain.SagaCompleted}
}

func TestOrderCompleted_CreatesTheProductsOfTheOrder(t *testing.T) {
	repo := &fakeRepo{}
	orderID := uuid.NewString()
	orders := &fakeOrders{order: domain.Order{ID: orderID, CustomerID: "c1", Items: []byte(`[{"id":"i1","offeringId":"o"}]`)}}

	require.NoError(t, newUC(repo, orders).OrderCompleted(context.Background(), completed(orderID)))

	assert.Equal(t, orderID, orders.asked)
	require.Len(t, repo.created, 1)
	assert.Equal(t, "c1", repo.created[0].CustomerID)
	assert.Equal(t, fixed, repo.created[0].CreatedAt)
}

func TestOrderCompleted_OtherStatusesAreIgnored(t *testing.T) {
	for _, status := range []string{"PENDING", "IN_PROGRESS", "FAILED", "TIMED_OUT", "COMPENSATING", ""} {
		repo, orders := &fakeRepo{}, &fakeOrders{}
		evt := domain.OrderCompletedEvent{Status: status, OrderID: "not even a uuid"}

		require.NoError(t, newUC(repo, orders).OrderCompleted(context.Background(), evt), status)

		assert.Zero(t, repo.calls, status)
		assert.Empty(t, orders.asked, status)
	}
}

func TestOrderCompleted_AnInvalidOrderIdIsRejected(t *testing.T) {
	orders := &fakeOrders{}

	err := newUC(&fakeRepo{}, orders).OrderCompleted(context.Background(), completed("nope"))

	assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
	assert.Empty(t, orders.asked)
}

func TestOrderCompleted_FailuresArePropagated(t *testing.T) {
	orderID := uuid.NewString()
	boom := errors.New("boom")

	t.Run("order source", func(t *testing.T) {
		err := newUC(&fakeRepo{}, &fakeOrders{err: domain.ErrOrderNotFound}).OrderCompleted(context.Background(), completed(orderID))
		assert.True(t, errors.Is(err, domain.ErrOrderNotFound))
	})
	t.Run("bad items", func(t *testing.T) {
		orders := &fakeOrders{order: domain.Order{Items: []byte(`{}`)}}
		err := newUC(&fakeRepo{}, orders).OrderCompleted(context.Background(), completed(orderID))
		assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
	})
	t.Run("repository", func(t *testing.T) {
		err := newUC(&fakeRepo{createEr: boom}, &fakeOrders{}).OrderCompleted(context.Background(), completed(orderID))
		assert.Equal(t, boom, err)
	})
}

func TestGetProduct(t *testing.T) {
	repo := &fakeRepo{product: domain.Product{ID: "p"}}
	uc := NewProductUseCase(repo, &fakeOrders{})

	_, err := uc.GetProduct(context.Background(), "not-a-uuid")
	assert.True(t, errors.Is(err, domain.ErrNotFound), "a non-UUID id never reaches the database")

	p, err := uc.GetProduct(context.Background(), uuid.NewString())
	require.NoError(t, err)
	assert.Equal(t, "p", p.ID)
}

func TestListProducts_PassesTheFilterAndPaging(t *testing.T) {
	repo := &fakeRepo{list: []domain.Product{{ID: "p"}}}

	got, err := NewProductUseCase(repo, &fakeOrders{}).ListProducts(context.Background(), "c1", 5, 10)

	require.NoError(t, err)
	assert.Len(t, got, 1)
	assert.Equal(t, [3]any{"c1", 5, 10}, repo.listArgs)
}
