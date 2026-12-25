package usecase_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/usecase"
)

var t0 = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)

type published struct {
	order    domain.Order
	previous string
}

// fakeRepo keeps the orders in memory; the fail fields make one call fail.
type fakeRepo struct {
	orders                             map[string]domain.Order
	createErr, findErr, saveErr, lsErr error
	locked                             []bool
}

func newRepo() *fakeRepo { return &fakeRepo{orders: map[string]domain.Order{}} }

func (r *fakeRepo) CreateOrder(_ context.Context, o domain.Order) (domain.Order, bool, error) {
	if r.createErr != nil {
		return domain.Order{}, false, r.createErr
	}
	for _, e := range r.orders {
		if e.ExternalID == o.ExternalID {
			return e, false, nil
		}
	}
	r.orders[o.ID] = o
	return o, true, nil
}

func (r *fakeRepo) FindOrder(_ context.Context, ref domain.OrderRef, forUpdate bool) (domain.Order, error) {
	r.locked = append(r.locked, forUpdate)
	if r.findErr != nil {
		return domain.Order{}, r.findErr
	}
	for _, e := range r.orders {
		if e.ID == ref.ID && ref.ID != "" || e.ExternalID == ref.ExternalID && ref.ExternalID != "" {
			return e, nil
		}
	}
	return domain.Order{}, domain.ErrNotFound
}

func (r *fakeRepo) SaveTransition(_ context.Context, o domain.Order) error {
	if r.saveErr != nil {
		return r.saveErr
	}
	r.orders[o.ID] = o
	return nil
}

func (r *fakeRepo) ListOrders(context.Context, domain.OrderFilter) ([]domain.Order, int64, error) {
	if r.lsErr != nil {
		return nil, 0, r.lsErr
	}
	var out []domain.Order
	for _, o := range r.orders {
		out = append(out, o)
	}
	return out, 7, nil
}

type fakeTM struct{ runs int }

func (m *fakeTM) Run(ctx context.Context, fn func(context.Context) error) error {
	m.runs++
	return fn(ctx)
}

type fakePub struct {
	events []published
	err    error
}

func (p *fakePub) PublishStateChanged(_ context.Context, o domain.Order, previous string) error {
	if p.err != nil {
		return p.err
	}
	p.events = append(p.events, published{o, previous})
	return nil
}

func setup() (*usecase.Service, *fakeRepo, *fakePub, *fakeTM) {
	repo, pub, tm := newRepo(), &fakePub{}, &fakeTM{}
	return usecase.New(repo, tm, pub, usecase.WithClock(func() time.Time { return t0 })), repo, pub, tm
}

func request() domain.OrderRequest {
	return domain.OrderRequest{
		ExternalID: "ord-1", OrderID: "ord-1",
		Items: []domain.ItemRequest{{ID: "i1.1", SpecificationID: "CFS_HSI"}},
	}
}

func TestCreateOrder_StoresAcknowledgedAndAnnounces(t *testing.T) {
	svc, repo, pub, tm := setup()

	o, created, err := svc.CreateOrder(context.Background(), request())

	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, domain.StateAcknowledged, o.State)
	assert.Equal(t, t0, o.CreatedAt)
	assert.Contains(t, repo.orders, o.ID)
	assert.Equal(t, 1, tm.runs)
	require.Len(t, pub.events, 1)
	assert.Equal(t, published{order: o, previous: ""}, pub.events[0])
}

func TestCreateOrder_RepeatedExternalIDStoresAndAnnouncesNothing(t *testing.T) {
	svc, _, pub, _ := setup()
	first, _, err := svc.CreateOrder(context.Background(), request())
	require.NoError(t, err)

	again, created, err := svc.CreateOrder(context.Background(), request())

	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, first.ID, again.ID)
	assert.Len(t, pub.events, 1)
}

func TestCreateOrder_Failures(t *testing.T) {
	t.Run("invalid request", func(t *testing.T) {
		svc, _, _, tm := setup()
		_, _, err := svc.CreateOrder(context.Background(), domain.OrderRequest{})
		assert.ErrorIs(t, err, domain.ErrInvalidRequest)
		assert.Zero(t, tm.runs, "nothing is attempted")
	})
	t.Run("store fails", func(t *testing.T) {
		svc, repo, pub, _ := setup()
		repo.createErr = errors.New("db down")
		_, _, err := svc.CreateOrder(context.Background(), request())
		assert.EqualError(t, err, "db down")
		assert.Empty(t, pub.events)
	})
	t.Run("event fails", func(t *testing.T) {
		svc, _, pub, _ := setup()
		pub.err = errors.New("outbox down")
		_, _, err := svc.CreateOrder(context.Background(), request())
		assert.EqualError(t, err, "outbox down")
	})
}

func byID(id string) domain.OrderRef { return domain.OrderRef{ID: id} }

func TestTransition_DrivesTheStateMachineAndAnnouncesEachChange(t *testing.T) {
	svc, repo, pub, _ := setup()
	o, _, err := svc.CreateOrder(context.Background(), request())
	require.NoError(t, err)

	for _, to := range []string{domain.StateInProgress, domain.StateCompleted} {
		got, err := svc.Transition(context.Background(), domain.TransitionRequest{Order: byID(o.ID), To: to})
		require.NoError(t, err)
		assert.Equal(t, to, got.State)
		assert.Equal(t, to, repo.orders[o.ID].State)
	}

	require.Len(t, pub.events, 3)
	assert.Equal(t, "acknowledged", pub.events[1].previous)
	assert.Equal(t, "inProgress", pub.events[2].previous)
	assert.Equal(t, "completed", pub.events[2].order.State)
	assert.NotContains(t, repo.locked, false, "the order is read under its row lock")
}

func TestTransition_ByExternalIDAndWithReason(t *testing.T) {
	svc, _, pub, _ := setup()
	_, _, err := svc.CreateOrder(context.Background(), request())
	require.NoError(t, err)

	got, err := svc.Transition(context.Background(), domain.TransitionRequest{
		Order: domain.OrderRef{ExternalID: "ord-1"}, To: domain.StateCancelled, Reason: "changed mind"})

	require.NoError(t, err)
	assert.Equal(t, "changed mind", got.CancellationReason)
	assert.Equal(t, "cancelled", pub.events[1].order.State)
}

func TestTransition_SameStateIsIdempotent(t *testing.T) {
	svc, _, pub, _ := setup()
	o, _, _ := svc.CreateOrder(context.Background(), request())
	_, err := svc.Transition(context.Background(), domain.TransitionRequest{Order: byID(o.ID), To: domain.StateInProgress})
	require.NoError(t, err)

	got, err := svc.Transition(context.Background(), domain.TransitionRequest{Order: byID(o.ID), To: domain.StateInProgress})

	require.NoError(t, err)
	assert.Equal(t, domain.StateInProgress, got.State)
	assert.Len(t, pub.events, 2, "no second event")
}

func TestTransition_Failures(t *testing.T) {
	ctx := context.Background()
	t.Run("invalid request", func(t *testing.T) {
		svc, _, _, tm := setup()
		_, err := svc.Transition(ctx, domain.TransitionRequest{})
		assert.ErrorIs(t, err, domain.ErrInvalidRequest)
		assert.Zero(t, tm.runs)
	})
	t.Run("unknown order", func(t *testing.T) {
		svc, _, _, _ := setup()
		_, err := svc.Transition(ctx, domain.TransitionRequest{Order: domain.OrderRef{ExternalID: "nobody"}, To: domain.StateInProgress})
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})
	t.Run("a move the machine forbids", func(t *testing.T) {
		svc, repo, pub, _ := setup()
		o, _, _ := svc.CreateOrder(ctx, request())
		_, err := svc.Transition(ctx, domain.TransitionRequest{Order: byID(o.ID), To: domain.StateCompleted})
		assert.ErrorIs(t, err, domain.ErrInvalidTransition)
		assert.Equal(t, domain.StateAcknowledged, repo.orders[o.ID].State)
		assert.Len(t, pub.events, 1)
	})
	t.Run("save fails", func(t *testing.T) {
		svc, repo, pub, _ := setup()
		o, _, _ := svc.CreateOrder(ctx, request())
		repo.saveErr = errors.New("db down")
		_, err := svc.Transition(ctx, domain.TransitionRequest{Order: byID(o.ID), To: domain.StateInProgress})
		assert.EqualError(t, err, "db down")
		assert.Len(t, pub.events, 1)
	})
	t.Run("event fails", func(t *testing.T) {
		svc, _, pub, _ := setup()
		o, _, _ := svc.CreateOrder(ctx, request())
		pub.err = errors.New("outbox down")
		_, err := svc.Transition(ctx, domain.TransitionRequest{Order: byID(o.ID), To: domain.StateInProgress})
		assert.EqualError(t, err, "outbox down")
	})
}

func TestReads(t *testing.T) {
	svc, repo, _, _ := setup()
	o, _, _ := svc.CreateOrder(context.Background(), request())

	got, err := svc.GetOrder(context.Background(), o.ID)
	require.NoError(t, err)
	assert.Equal(t, o.ID, got.ID)
	assert.Equal(t, false, repo.locked[len(repo.locked)-1], "a read takes no lock")

	_, err = svc.GetOrder(context.Background(), "2b0f2d8e-6c63-4b0e-9f3a-0d2a1c1b7a11")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	list, total, err := svc.ListOrders(context.Background(), domain.OrderFilter{})
	require.NoError(t, err)
	assert.Len(t, list, 1)
	assert.EqualValues(t, 7, total)

	repo.lsErr = errors.New("db down")
	_, _, err = svc.ListOrders(context.Background(), domain.OrderFilter{})
	assert.EqualError(t, err, "db down")
}
