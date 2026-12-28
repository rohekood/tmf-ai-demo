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
	created   []domain.Product
	calls     int
	createEr  error
	product   domain.Product
	getErr    error
	list      []domain.Product
	listArgs  [3]any
	listTotal int

	terminateErr error
	terminated   []string
	terminatedBy string
	terminatedAt time.Time
}

func (f *fakeRepo) TerminateProducts(_ context.Context, customer string, ids []string, at time.Time) error {
	f.terminated, f.terminatedBy, f.terminatedAt = ids, customer, at
	return f.terminateErr
}

func (f *fakeRepo) CreateProducts(_ context.Context, p []domain.Product) error {
	f.calls++
	f.created = append(f.created, p...)
	return f.createEr
}
func (f *fakeRepo) GetProduct(context.Context, string) (domain.Product, error) {
	return f.product, f.getErr
}
func (f *fakeRepo) ListProducts(_ context.Context, c string, o, l int) ([]domain.Product, int, error) {
	f.listArgs = [3]any{c, o, l}
	return f.list, f.listTotal, f.getErr
}

var fixed = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func newUC(repo *fakeRepo) *productUseCase {
	return &productUseCase{repo: repo, now: func() time.Time { return fixed }}
}

func completed(orderID string) domain.OrderCompletedEvent {
	return domain.OrderCompletedEvent{
		SagaID: uuid.NewString(), OrderID: orderID, CustomerID: "c1",
		Items: []byte(`[{"id":"i1","offeringId":"o"}]`),
	}
}

func TestOrderCompleted_CreatesTheProductsOfTheEventsItems(t *testing.T) {
	repo := &fakeRepo{}

	require.NoError(t, newUC(repo).OrderCompleted(context.Background(), completed(uuid.NewString())))

	require.Len(t, repo.created, 1)
	assert.Equal(t, "c1", repo.created[0].CustomerID)
	assert.Equal(t, "i1", repo.created[0].OrderItemID)
	assert.Equal(t, fixed, repo.created[0].CreatedAt)
}

func TestOrderCompleted_FailuresArePropagated(t *testing.T) {
	boom := errors.New("boom")

	t.Run("invalid order id", func(t *testing.T) {
		repo := &fakeRepo{}
		err := newUC(repo).OrderCompleted(context.Background(), completed("nope"))
		assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
		assert.Zero(t, repo.calls)
	})
	t.Run("bad items", func(t *testing.T) {
		evt := completed(uuid.NewString())
		evt.Items = []byte(`{}`)
		repo := &fakeRepo{}
		err := newUC(repo).OrderCompleted(context.Background(), evt)
		assert.True(t, errors.Is(err, domain.ErrInvalidEvent))
		assert.Zero(t, repo.calls)
	})
	t.Run("repository", func(t *testing.T) {
		err := newUC(&fakeRepo{createEr: boom}).OrderCompleted(context.Background(), completed(uuid.NewString()))
		assert.Equal(t, boom, err)
	})
}

func TestGetProduct(t *testing.T) {
	repo := &fakeRepo{product: domain.Product{ID: "p"}}
	uc := NewProductUseCase(repo)

	_, err := uc.GetProduct(context.Background(), "not-a-uuid")
	assert.True(t, errors.Is(err, domain.ErrNotFound), "a non-UUID id never reaches the database")

	p, err := uc.GetProduct(context.Background(), uuid.NewString())
	require.NoError(t, err)
	assert.Equal(t, "p", p.ID)
}

func TestListProducts_PassesTheFilterAndPaging(t *testing.T) {
	repo := &fakeRepo{list: []domain.Product{{ID: "p"}}, listTotal: 9}

	got, total, err := NewProductUseCase(repo).ListProducts(context.Background(), "c1", 5, 10)

	require.NoError(t, err)
	assert.Len(t, got, 1)
	assert.Equal(t, 9, total)
	assert.Equal(t, [3]any{"c1", 5, 10}, repo.listArgs)
}

func termination(items string) domain.TerminationRequestedEvent {
	return domain.TerminationRequestedEvent{OrderID: uuid.NewString(), CustomerID: "c1", Date: fixed, Items: []byte(items)}
}

func TestTerminationRequested_EndsTheProductsOfTheDeleteItems(t *testing.T) {
	a, b := uuid.NewString(), uuid.NewString()
	repo := &fakeRepo{}

	err := newUC(repo).TerminationRequested(context.Background(),
		termination(`[{"action":"delete","product":{"id":"`+a+`"}},{"action":"delete","product":{"id":"`+b+`"}}]`))

	require.NoError(t, err)
	assert.Equal(t, []string{a, b}, repo.terminated)
	assert.Equal(t, "c1", repo.terminatedBy)
	assert.Equal(t, fixed, repo.terminatedAt)
}

func TestTerminationRequested_FailuresArePropagated(t *testing.T) {
	boom := errors.New("db down")
	err := newUC(&fakeRepo{terminateErr: boom}).TerminationRequested(context.Background(),
		termination(`[{"action":"delete","product":{"id":"`+uuid.NewString()+`"}}]`))
	assert.ErrorIs(t, err, boom)

	repo := &fakeRepo{}
	err = newUC(repo).TerminationRequested(context.Background(), termination(`[]`))
	assert.ErrorIs(t, err, domain.ErrInvalidEvent)
	assert.Empty(t, repo.terminated)
}
