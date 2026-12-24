package usecase

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/agreement/internal/core/domain"
	"tmf/services/agreement/internal/core/ports"
)

type fakeRepo struct {
	created   []domain.Agreement
	calls     int
	createEr  error
	agreement domain.Agreement
	getErr    error
	list      []domain.Agreement
	listArgs  [3]any

	saved     []domain.Agreement
	savedFrom []string
	saveErr   error

	pending    []domain.PendingOrder
	added      []string // "orderID|sagaID|cause"
	deleted    []string
	addErr     error
	pendingErr error
	deleteErr  error
}

func (f *fakeRepo) AddPendingOrder(_ context.Context, orderID, sagaID, cause string) error {
	f.added = append(f.added, orderID+"|"+sagaID+"|"+cause)
	return f.addErr
}
func (f *fakeRepo) ListPendingOrders(context.Context, int) ([]domain.PendingOrder, error) {
	return f.pending, f.pendingErr
}
func (f *fakeRepo) DeletePendingOrder(_ context.Context, id string) error {
	f.deleted = append(f.deleted, id)
	return f.deleteErr
}

func (f *fakeRepo) CreateAgreement(_ context.Context, a domain.Agreement) error {
	f.calls++
	f.created = append(f.created, a)
	return f.createEr
}
func (f *fakeRepo) GetAgreement(context.Context, string) (domain.Agreement, error) {
	return f.agreement, f.getErr
}
func (f *fakeRepo) ListAgreements(_ context.Context, flt ports.Filter, o, l int) ([]domain.Agreement, error) {
	f.listArgs = [3]any{flt, o, l}
	return f.list, f.getErr
}
func (f *fakeRepo) SaveSignature(_ context.Context, a domain.Agreement, from string) error {
	f.saved = append(f.saved, a)
	f.savedFrom = append(f.savedFrom, from)
	return f.saveErr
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

const validity = 30 * 24 * time.Hour

func newUC(repo *fakeRepo, orders *fakeOrders) *agreementUseCase {
	return &agreementUseCase{repo: repo, orders: orders, now: func() time.Time { return fixed }, validity: validity}
}

func completed(orderID string) domain.OrderCompletedEvent {
	return domain.OrderCompletedEvent{SagaID: uuid.NewString(), OrderID: orderID, Status: domain.SagaCompleted}
}

func TestOrderCompleted_CreatesTheAgreementOfTheOrder(t *testing.T) {
	repo := &fakeRepo{}
	orderID := uuid.NewString()
	orders := &fakeOrders{order: domain.Order{ID: orderID, CustomerID: "c1", Items: []byte(`[{"id":"i1","offeringId":"o"}]`)}}

	require.NoError(t, newUC(repo, orders).OrderCompleted(context.Background(), completed(orderID)))

	assert.Equal(t, orderID, orders.asked)
	require.Len(t, repo.created, 1)
	assert.Equal(t, "c1", repo.created[0].CustomerID)
	assert.Equal(t, orderID, repo.created[0].OrderID)
	assert.Equal(t, fixed, repo.created[0].CreatedAt)
	assert.Equal(t, fixed.Add(validity), repo.created[0].ValidUntil)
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

func TestGetAgreement(t *testing.T) {
	repo := &fakeRepo{agreement: domain.Agreement{ID: "p"}}
	uc := NewAgreementUseCase(repo, &fakeOrders{}, 0, validity)

	_, err := uc.GetAgreement(context.Background(), "not-a-uuid")
	assert.True(t, errors.Is(err, domain.ErrNotFound), "a non-UUID id never reaches the database")

	p, err := uc.GetAgreement(context.Background(), uuid.NewString())
	require.NoError(t, err)
	assert.Equal(t, "p", p.ID)
}

func TestListAgreements_PassesTheFilterAndPaging(t *testing.T) {
	repo := &fakeRepo{list: []domain.Agreement{{ID: "p"}}}

	got, err := NewAgreementUseCase(repo, &fakeOrders{}, 0, validity).ListAgreements(context.Background(), ports.Filter{CustomerID: "c1"}, 5, 10)

	require.NoError(t, err)
	assert.Len(t, got, 1)
	assert.Equal(t, [3]any{ports.Filter{CustomerID: "c1"}, 5, 10}, repo.listArgs)
}

func TestOrderCompleted_RecordsTheOrderWhenItsAgreementCannotBeCreatedYet(t *testing.T) {
	orderID := uuid.NewString()
	evt := completed(orderID)
	outage := errors.New("connection refused")

	t.Run("order management down", func(t *testing.T) {
		repo := &fakeRepo{}
		err := newUC(repo, &fakeOrders{err: outage}).OrderCompleted(context.Background(), evt)
		assert.ErrorIs(t, err, outage)
		require.Len(t, repo.added, 1)
		assert.Contains(t, repo.added[0], orderID+"|"+evt.SagaID+"|read order")
	})
	t.Run("database down", func(t *testing.T) {
		repo := &fakeRepo{createEr: outage}
		err := newUC(repo, &fakeOrders{}).OrderCompleted(context.Background(), evt)
		assert.ErrorIs(t, err, outage)
		assert.Len(t, repo.added, 1)
	})
	t.Run("recording fails too: the original error is returned", func(t *testing.T) {
		repo := &fakeRepo{addErr: errors.New("db down")}
		err := newUC(repo, &fakeOrders{err: outage}).OrderCompleted(context.Background(), evt)
		assert.ErrorIs(t, err, outage)
	})
	t.Run("a permanent failure is not recorded", func(t *testing.T) {
		repo := &fakeRepo{}
		_ = newUC(repo, &fakeOrders{err: domain.ErrOrderNotFound}).OrderCompleted(context.Background(), evt)
		assert.Empty(t, repo.added)
	})
	t.Run("success forgets the pending record", func(t *testing.T) {
		repo := &fakeRepo{}
		require.NoError(t, newUC(repo, &fakeOrders{}).OrderCompleted(context.Background(), evt))
		assert.Equal(t, []string{orderID}, repo.deleted)
		assert.Empty(t, repo.added)
	})
	t.Run("forgetting the record fails: retried", func(t *testing.T) {
		repo := &fakeRepo{deleteErr: errors.New("db down")}
		assert.Error(t, newUC(repo, &fakeOrders{}).OrderCompleted(context.Background(), evt))
	})
}

func TestReconcilePending(t *testing.T) {
	good, perm, flaky := uuid.NewString(), uuid.NewString(), uuid.NewString()
	pending := []domain.PendingOrder{{OrderID: good, SagaID: "s1"}, {OrderID: perm}, {OrderID: flaky, SagaID: "s3"}}
	outage := errors.New("connection refused")
	orders := orderFunc(func(id string) (domain.Order, error) {
		switch id {
		case perm:
			return domain.Order{}, domain.ErrOrderNotFound
		case flaky:
			return domain.Order{}, outage
		}
		return domain.Order{ID: id, CustomerID: "c1", Items: []byte(`[{"id":"i1","offeringId":"o"}]`)}, nil
	})
	repo := &fakeRepo{pending: pending, deleteErr: nil}
	uc := &agreementUseCase{repo: repo, orders: orders, now: func() time.Time { return fixed }, validity: validity}

	n, err := uc.ReconcilePending(context.Background(), 10)

	require.NoError(t, err)
	assert.Equal(t, 1, n, "only the order that now succeeds counts")
	require.Len(t, repo.created, 1)
	assert.Equal(t, good, repo.created[0].OrderID)
	assert.Equal(t, []string{good, perm}, repo.deleted, "recovered and permanently failing orders are forgotten")
	require.Len(t, repo.added, 1, "a still failing order keeps its record, with the fresh error")
	assert.Contains(t, repo.added[0], flaky+"|s3|read order")
}

func TestReconcilePending_Failures(t *testing.T) {
	t.Run("listing", func(t *testing.T) {
		boom := errors.New("boom")
		_, err := newUC(&fakeRepo{pendingErr: boom}, &fakeOrders{}).ReconcilePending(context.Background(), 1)
		assert.Equal(t, boom, err)
	})
	t.Run("dropping a permanent failure fails: logged, the sweep goes on", func(t *testing.T) {
		repo := &fakeRepo{pending: []domain.PendingOrder{{OrderID: uuid.NewString()}}, deleteErr: errors.New("db down")}
		n, err := newUC(repo, &fakeOrders{err: domain.ErrOrderNotFound}).ReconcilePending(context.Background(), 1)
		require.NoError(t, err)
		assert.Zero(t, n)
	})
}

type orderFunc func(string) (domain.Order, error)

func (f orderFunc) GetOrder(_ context.Context, id string) (domain.Order, error) { return f(id) }

func TestReconcilePending_DropsOrdersPastTheTTL(t *testing.T) {
	expired, fresh, edge := uuid.NewString(), uuid.NewString(), uuid.NewString()
	outage := errors.New("connection refused")
	repo := &fakeRepo{pending: []domain.PendingOrder{
		{OrderID: expired, SagaID: "s1", CreatedAt: fixed.Add(-25 * time.Hour), LastError: "boom"},
		{OrderID: fresh, SagaID: "s2", CreatedAt: fixed.Add(-time.Hour)},
		{OrderID: edge, SagaID: "s3", CreatedAt: fixed.Add(-24 * time.Hour)},
	}}
	orders := &fakeOrders{err: outage}
	uc := newUC(repo, orders)
	uc.pendingTTL = 24 * time.Hour

	n, err := uc.ReconcilePending(context.Background(), 10)

	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, []string{expired}, repo.deleted, "only the expired order is dropped, without a retry")
	require.Len(t, repo.added, 2, "the others are retried and refreshed (rotated to the back)")
	assert.Contains(t, repo.added[0], fresh+"|s2|")
	assert.Contains(t, repo.added[1], edge+"|s3|")
	assert.NotEqual(t, expired, orders.asked, "an expired order is not read again")
}

func TestReconcilePending_NoTTLKeepsOrdersForever(t *testing.T) {
	repo := &fakeRepo{pending: []domain.PendingOrder{{OrderID: uuid.NewString(), CreatedAt: fixed.Add(-10000 * time.Hour)}}}
	_, err := newUC(repo, &fakeOrders{err: errors.New("down")}).ReconcilePending(context.Background(), 1)
	require.NoError(t, err)
	assert.Empty(t, repo.deleted)
	assert.Len(t, repo.added, 1)
}

func TestReconcilePending_ExpiredOrderWhoseDeleteFailsIsLoggedAndSkipped(t *testing.T) {
	repo := &fakeRepo{pending: []domain.PendingOrder{{OrderID: uuid.NewString(), CreatedAt: fixed.Add(-time.Hour)}}, deleteErr: errors.New("db down")}
	uc := newUC(repo, &fakeOrders{})
	uc.pendingTTL = time.Minute
	n, err := uc.ReconcilePending(context.Background(), 1)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestReconcilePending_RejectedOrderIsDropped(t *testing.T) {
	id := uuid.NewString()
	repo := &fakeRepo{pending: []domain.PendingOrder{{OrderID: id}}}
	_, err := newUC(repo, &fakeOrders{err: domain.ErrOrderRejected}).ReconcilePending(context.Background(), 1)
	require.NoError(t, err)
	assert.Equal(t, []string{id}, repo.deleted)
	assert.Empty(t, repo.added)
}

func TestSignAgreement(t *testing.T) {
	id := uuid.NewString()
	open := domain.Agreement{ID: id, SignatureState: domain.SignatureAwaiting, ValidUntil: fixed.Add(time.Hour)}

	t.Run("signs and saves against the state it read", func(t *testing.T) {
		repo := &fakeRepo{agreement: open}
		got, err := newUC(repo, &fakeOrders{}).SignAgreement(context.Background(), id, "signed", "written")
		require.NoError(t, err)
		assert.Equal(t, domain.SignatureSigned, got.SignatureState)
		assert.Equal(t, domain.RepresentationWritten, got.SignatureRepresentation)
		require.Len(t, repo.saved, 1)
		assert.Equal(t, got, repo.saved[0])
		assert.Equal(t, []string{domain.SignatureAwaiting}, repo.savedFrom)
	})
	t.Run("a repeated answer is not saved again", func(t *testing.T) {
		signed := open
		signed.SignatureState = domain.SignatureSigned
		repo := &fakeRepo{agreement: signed}
		got, err := newUC(repo, &fakeOrders{}).SignAgreement(context.Background(), id, "signed", "")
		require.NoError(t, err)
		assert.Equal(t, signed, got)
		assert.Empty(t, repo.saved)
	})
	t.Run("refusals", func(t *testing.T) {
		repo := &fakeRepo{agreement: open}
		_, err := newUC(repo, &fakeOrders{}).SignAgreement(context.Background(), id, "approved", "")
		assert.True(t, errors.Is(err, domain.ErrInvalidSignature))
		assert.Empty(t, repo.saved)
	})
	t.Run("unknown agreement", func(t *testing.T) {
		_, err := newUC(&fakeRepo{}, &fakeOrders{}).SignAgreement(context.Background(), "nope", "signed", "")
		assert.True(t, errors.Is(err, domain.ErrNotFound))
	})
	t.Run("answered concurrently", func(t *testing.T) {
		repo := &fakeRepo{agreement: open, saveErr: domain.ErrInvalidTransition}
		_, err := newUC(repo, &fakeOrders{}).SignAgreement(context.Background(), id, "declined", "")
		assert.True(t, errors.Is(err, domain.ErrInvalidTransition))
	})
}
