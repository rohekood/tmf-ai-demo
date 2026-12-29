package usecase

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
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

	eraseResult domain.ErasureResult
	eraseErr    error
	erased      []string
}

func (f *fakeRepo) EraseCustomer(_ context.Context, id string) (domain.ErasureResult, error) {
	f.erased = append(f.erased, id)
	return f.eraseResult, f.eraseErr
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

var testKeys = func() *erasure.Keys {
	keys, err := erasure.LoadConsumerKeys(func(k string) string {
		if k == erasure.EnvAppEnv {
			return "test"
		}
		return ""
	})
	if err != nil {
		panic(err)
	}
	return keys
}()

// fakeConfirmations records the confirmations it is asked to publish.
type fakeConfirmations struct {
	sent []erasure.Confirmation
	ctxs []context.Context
	err  error
}

func (f *fakeConfirmations) Publish(ctx context.Context, c erasure.Confirmation) error {
	f.ctxs = append(f.ctxs, ctx)
	f.sent = append(f.sent, c)
	return f.err
}

func newUC(repo *fakeRepo) *productUseCase {
	return &productUseCase{repo: repo, keys: testKeys, confirmations: &fakeConfirmations{}, now: func() time.Time { return fixed }}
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
	uc := NewProductUseCase(repo, testKeys, nil)

	_, err := uc.GetProduct(context.Background(), "not-a-uuid")
	assert.True(t, errors.Is(err, domain.ErrNotFound), "a non-UUID id never reaches the database")

	p, err := uc.GetProduct(context.Background(), uuid.NewString())
	require.NoError(t, err)
	assert.Equal(t, "p", p.ID)
}

func TestListProducts_PassesTheFilterAndPaging(t *testing.T) {
	repo := &fakeRepo{list: []domain.Product{{ID: "p"}}, listTotal: 9}

	got, total, err := NewProductUseCase(repo, testKeys, nil).ListProducts(context.Background(), "c1", 5, 10)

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

func TestEraseCustomer_ErasesThenConfirmsWithTheRefAndTheCounts(t *testing.T) {
	repo := &fakeRepo{eraseResult: domain.ErasureResult{Products: 3, AuditRows: 5}}
	conf := &fakeConfirmations{}
	uc := &productUseCase{repo: repo, keys: testKeys, confirmations: conf, now: func() time.Time { return fixed }}

	require.NoError(t, uc.EraseCustomer(context.Background(), "cust-1"))

	assert.Equal(t, []string{"cust-1"}, repo.erased)
	require.Len(t, conf.sent, 1)
	c := conf.sent[0]
	assert.Equal(t, testKeys.CustomerRef("cust-1"), c.CustomerRef)
	assert.NotContains(t, c.CustomerRef, "cust-1")
	assert.Equal(t, "product-inventory", c.Service)
	assert.Equal(t, erasure.OutcomeErased, c.Outcome)
	assert.Equal(t, fixed, c.ErasedAt)
	assert.Equal(t, map[string]int64{"products": 3, "audit.logged_actions": 5}, c.Counts)
}

func TestEraseCustomer_ANothingFoundErasureStillConfirms(t *testing.T) {
	conf := &fakeConfirmations{}
	uc := &productUseCase{repo: &fakeRepo{}, keys: testKeys, confirmations: conf, now: time.Now}

	require.NoError(t, uc.EraseCustomer(context.Background(), "cust-1"))

	require.Len(t, conf.sent, 1)
	assert.Equal(t, erasure.OutcomeNothingFound, conf.sent[0].Outcome, "also a rerun: the first confirmation may have been lost")
}

func TestEraseCustomer_FailuresAreReturnedForARetry(t *testing.T) {
	boom := errors.New("boom")
	t.Run("repository publishes nothing", func(t *testing.T) {
		conf := &fakeConfirmations{}
		uc := &productUseCase{repo: &fakeRepo{eraseErr: boom}, keys: testKeys, confirmations: conf, now: time.Now}
		assert.Equal(t, boom, uc.EraseCustomer(context.Background(), "c"))
		assert.Empty(t, conf.sent)
	})
	t.Run("confirmation", func(t *testing.T) {
		uc := &productUseCase{repo: &fakeRepo{}, keys: testKeys, confirmations: &fakeConfirmations{err: boom}, now: time.Now}
		assert.Equal(t, boom, uc.EraseCustomer(context.Background(), "c"))
	})
	t.Run("blank id", func(t *testing.T) {
		conf := &fakeConfirmations{}
		uc := &productUseCase{repo: &fakeRepo{}, keys: testKeys, confirmations: conf, now: time.Now}
		assert.ErrorIs(t, uc.EraseCustomer(context.Background(), ""), erasure.ErrInvalidCustomerID)
		assert.Empty(t, conf.sent)
	})
}

// The confirmation is published with a context holding the correlation id and nothing that the
// publisher turns into an identity header (X-User-ID, user, Authorization).
func TestEraseCustomer_ConfirmsWithoutTheInboundIdentity(t *testing.T) {
	conf := &fakeConfirmations{}
	uc := &productUseCase{repo: &fakeRepo{}, keys: testKeys, confirmations: conf, now: func() time.Time { return fixed }}
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyCorrelationID, "corr-1")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, "cust-1")
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderUserID), "cust-1")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUser, "cust-1")
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderAuthorization), "Bearer cust-1")

	require.NoError(t, uc.EraseCustomer(ctx, "cust-1"))

	require.Len(t, conf.ctxs, 1)
	out := conf.ctxs[0]
	assert.Equal(t, "corr-1", out.Value(rabbitmq.ContextKeyCorrelationID))
	for _, k := range []any{rabbitmq.ContextKeyUserID, rabbitmq.Key(rabbitmq.HeaderUserID), rabbitmq.ContextKeyUser, rabbitmq.Key(rabbitmq.HeaderAuthorization)} {
		assert.Nil(t, out.Value(k), "%v must not reach the confirmation", k)
	}
}
