package usecase_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/assurance/internal/core/domain"
	"tmf/services/assurance/internal/core/ports"
	"tmf/services/assurance/internal/usecase"
)

const orderID = "0b6c3e0e-3f7a-4c0a-9a0e-6d0f6f0a1b2c"

// memOrderRepo is an in-memory ports.OrderSLARepository; failOn names the call that fails.
type memOrderRepo struct {
	clocks        map[string]domain.OrderSLA // by order id
	failOn        string
	lockedByOther map[string]bool
	staleLock     bool
	// racer, when set, is inserted by the first tombstone insert before it runs: another replica's
	// created event won the row between this end event's lock and its insert.
	racer *domain.OrderSLA
}

func newOrderRepo() *memOrderRepo { return &memOrderRepo{clocks: map[string]domain.OrderSLA{}} }

func (r *memOrderRepo) fail(op string) error {
	if r.failOn == op {
		return errBoom
	}
	return nil
}

func (r *memOrderRepo) byID(id string) (domain.OrderSLA, bool) {
	for _, c := range r.clocks {
		if c.ID == id {
			return c, true
		}
	}
	return domain.OrderSLA{}, false
}

func (r *memOrderRepo) CreateOrderSLA(_ context.Context, s domain.OrderSLA) (bool, error) {
	if err := r.fail("create"); err != nil {
		return false, err
	}
	if r.racer != nil && s.CustomerID == "" {
		r.clocks[r.racer.OrderID] = *r.racer
		r.racer = nil
	}
	if _, ok := r.clocks[s.OrderID]; ok {
		return false, nil
	}
	r.clocks[s.OrderID] = s
	return true, nil
}

func (r *memOrderRepo) FindOrderSLA(_ context.Context, orderID string) (domain.OrderSLA, error) {
	if err := r.fail("find"); err != nil {
		return domain.OrderSLA{}, err
	}
	c, ok := r.clocks[orderID]
	if !ok {
		return domain.OrderSLA{}, domain.ErrNotFound
	}
	return c, nil
}

func (r *memOrderRepo) ListPendingOrders(_ context.Context, now time.Time, limit int) ([]domain.OrderSLA, error) {
	if err := r.fail("listPending"); err != nil {
		return nil, err
	}
	var out []domain.OrderSLA
	for _, c := range r.clocks {
		if c.Status == domain.OrderSLAPending && !c.NextAttemptAt.After(now) && len(out) < limit {
			out = append(out, c)
		}
	}
	return out, nil
}

func (r *memOrderRepo) ClaimPendingOrder(_ context.Context, id string, now, until time.Time) (domain.OrderSLA, error) {
	if err := r.fail("claimPending"); err != nil {
		return domain.OrderSLA{}, err
	}
	c, _ := r.byID(id)
	if r.lockedByOther[id] || c.Status != domain.OrderSLAPending || c.NextAttemptAt.After(now) {
		return domain.OrderSLA{}, domain.ErrNotFound
	}
	c.NextAttemptAt = &until
	r.clocks[c.OrderID] = c
	return c, nil
}

func (r *memOrderRepo) LockPendingOrder(_ context.Context, id string, claimedUntil time.Time) (domain.OrderSLA, error) {
	if err := r.fail("lockPending"); err != nil {
		return domain.OrderSLA{}, err
	}
	c, _ := r.byID(id)
	if r.lockedByOther[id] || c.Status != domain.OrderSLAPending || c.NextAttemptAt == nil || !c.NextAttemptAt.Equal(claimedUntil) {
		return domain.OrderSLA{}, domain.ErrNotFound
	}
	return c, nil
}

func (r *memOrderRepo) SaveOrderSLAClassification(_ context.Context, s domain.OrderSLA) error {
	if err := r.fail("saveClassification"); err != nil {
		return err
	}
	r.clocks[s.OrderID] = s
	return nil
}

func (r *memOrderRepo) LockOrderSLA(_ context.Context, orderID string) (domain.OrderSLA, error) {
	if err := r.fail("lock"); err != nil {
		return domain.OrderSLA{}, err
	}
	c, ok := r.clocks[orderID]
	if !ok {
		return domain.OrderSLA{}, domain.ErrNotFound
	}
	return c, nil
}

func (r *memOrderRepo) SaveOrderSLAClose(_ context.Context, s domain.OrderSLA) error {
	if err := r.fail("saveClose"); err != nil {
		return err
	}
	r.clocks[s.OrderID] = s
	return nil
}

func (r *memOrderRepo) ListOverdueOrders(_ context.Context, now time.Time, limit int) ([]string, error) {
	if err := r.fail("listOverdue"); err != nil {
		return nil, err
	}
	var ids []string
	for _, c := range r.clocks {
		if c.Status == domain.OrderSLAOpen && c.BreachedAt == nil && c.DueAt.Before(now) && len(ids) < limit {
			ids = append(ids, c.ID)
		}
	}
	return ids, nil
}

func (r *memOrderRepo) LockOverdueOrder(_ context.Context, id string, now time.Time) (domain.OrderSLA, error) {
	if err := r.fail("lockOverdue"); err != nil {
		return domain.OrderSLA{}, err
	}
	c, _ := r.byID(id)
	if r.lockedByOther[id] {
		return domain.OrderSLA{}, domain.ErrNotFound
	}
	if r.staleLock {
		c.Status = domain.OrderSLAFulfilled
		return c, nil
	}
	if c.Status != domain.OrderSLAOpen || c.BreachedAt != nil || !c.DueAt.Before(now) {
		return domain.OrderSLA{}, domain.ErrNotFound
	}
	return c, nil
}

func (r *memOrderRepo) SaveOrderSLABreach(_ context.Context, s domain.OrderSLA) error {
	if err := r.fail("saveBreach"); err != nil {
		return err
	}
	r.clocks[s.OrderID] = s
	return nil
}

// orderTx mirrors the rollback: a failed unit leaves no trace.
type orderTx struct{ repo *memOrderRepo }

func (m orderTx) Run(ctx context.Context, fn func(context.Context) error) error {
	snapshot := map[string]domain.OrderSLA{}
	for k, v := range m.repo.clocks {
		snapshot[k] = v
	}
	if err := fn(ctx); err != nil {
		m.repo.clocks = snapshot
		return err
	}
	return nil
}

type orderPub struct {
	breached []domain.OrderSLA
	fail     bool
}

func (p *orderPub) PublishOrderSLABreached(_ context.Context, s domain.OrderSLA) error {
	if p.fail {
		return errBoom
	}
	p.breached = append(p.breached, s)
	return nil
}

// customers answers the party type by customer id.
type customers struct {
	types map[string]string
	err   error
	calls int
	// onCall, when set, runs once inside the next call (the RPC in flight).
	onCall func()
	// each, when set, runs inside every call.
	each func()
}

func (c *customers) PartyType(_ context.Context, id string) (string, error) {
	c.calls++
	if c.each != nil {
		c.each()
	}
	if f := c.onCall; f != nil {
		c.onCall = nil
		f()
	}
	if c.err != nil {
		return "", c.err
	}
	t, ok := c.types[id]
	if !ok {
		return "", domain.ErrNotFound
	}
	return t, nil
}

type orderEnv struct {
	uc    *usecase.OrderSLA
	repo  *memOrderRepo
	pub   *orderPub
	cust  *customers
	clock *time.Time
}

func newOrderEnv(rules domain.OrderSLARules) orderEnv {
	repo, p := newOrderRepo(), &orderPub{}
	cust := &customers{types: map[string]string{"org-1": "Organization", "cust-1": "Individual", "robot": "Robot", "blank": ""}}
	clock := at
	opts := []usecase.OrderSLAOption{usecase.WithOrderClock(func() time.Time { return clock })}
	if rules != nil {
		opts = append(opts, usecase.WithOrderSLARules(rules))
	}
	uc := usecase.NewOrderSLA(repo, orderTx{repo}, p, cust, opts...)
	return orderEnv{uc: uc, repo: repo, pub: p, cust: cust, clock: &clock}
}

func placed(customer string) domain.PlacedOrder {
	return domain.PlacedOrder{OrderID: orderID, SagaID: "saga-1", CustomerID: customer}
}

func TestStartOrderClock_DueDateFromTheRuleTableForB2BOnly(t *testing.T) {
	ctx := context.Background()
	e := newOrderEnv(domain.OrderSLARules{"*": 96 * time.Hour, "org-1": 48 * time.Hour})

	started, err := e.uc.StartOrderClock(ctx, placed("org-1"))
	require.NoError(t, err)
	assert.True(t, started)
	c := e.repo.clocks[orderID]
	assert.Equal(t, domain.OrderSLAOpen, c.Status)
	assert.Equal(t, at.Add(48*time.Hour), c.DueAt, "the customer's own rule")
	assert.Equal(t, at, c.PlacedAt)

	// a second B2B order falls back to the default rule
	e2 := newOrderEnv(domain.OrderSLARules{"*": 96 * time.Hour})
	_, err = e2.uc.StartOrderClock(ctx, placed("org-1"))
	require.NoError(t, err)
	assert.Equal(t, at.Add(96*time.Hour), e2.repo.clocks[orderID].DueAt)

	e3 := newOrderEnv(nil)
	_, err = e3.uc.StartOrderClock(ctx, placed("org-1"))
	require.NoError(t, err)
	assert.Equal(t, at.Add(domain.DefaultOrderSLA), e3.repo.clocks[orderID].DueAt, "the default table applies")
}

func TestStartOrderClock_NoClockForB2CNoCustomerOrAnUnclassifiedOne(t *testing.T) {
	ctx := context.Background()
	e := newOrderEnv(nil)

	started, err := e.uc.StartOrderClock(ctx, placed("cust-1"))
	require.NoError(t, err)
	assert.False(t, started, "an Individual is B2C")

	started, err = e.uc.StartOrderClock(ctx, placed(""))
	require.NoError(t, err)
	assert.False(t, started)
	assert.Equal(t, 1, e.cust.calls, "an order without a customer asks nobody")
	assert.Empty(t, e.repo.clocks)

	for _, c := range []string{"robot", "blank", "unknown"} {
		_, err = e.uc.StartOrderClock(ctx, placed(c))
		assert.ErrorIs(t, err, domain.ErrUnclassifiedCustomer, c)
	}
	assert.Empty(t, e.repo.clocks, "B2B is never guessed")
}

func TestStartOrderClock_Failures(t *testing.T) {
	ctx := context.Background()
	_, err := newOrderEnv(nil).uc.StartOrderClock(ctx, domain.PlacedOrder{OrderID: "x", CustomerID: "org-1"})
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)

	e := newOrderEnv(nil)
	e.repo.failOn = "find"
	_, err = e.uc.StartOrderClock(ctx, placed("org-1"))
	assert.ErrorIs(t, err, errBoom)

	e = newOrderEnv(nil)
	e.cust.err = errBoom
	e.repo.failOn = "create"
	_, err = e.uc.StartOrderClock(ctx, placed("org-1"))
	assert.ErrorIs(t, err, errBoom, "a lookup failure that cannot even be kept pending is retried by the consumer")

	e = newOrderEnv(domain.OrderSLARules{"other": time.Hour})
	_, err = e.uc.StartOrderClock(ctx, placed("org-1"))
	assert.Error(t, err, "no rule at all")

	e = newOrderEnv(nil)
	e.repo.failOn = "create"
	_, err = e.uc.StartOrderClock(ctx, placed("org-1"))
	assert.ErrorIs(t, err, errBoom)
}

func TestStartOrderClock_ARedeliveryStartsNothingAndNeverReopens(t *testing.T) {
	ctx := context.Background()
	e := newOrderEnv(nil)
	_, err := e.uc.StartOrderClock(ctx, placed("org-1"))
	require.NoError(t, err)
	_, err = e.uc.EndOrderClock(ctx, orderID, domain.OrderSLAFulfilled)
	require.NoError(t, err)

	*e.clock = at.Add(time.Hour)
	started, err := e.uc.StartOrderClock(ctx, placed("org-1"))

	require.NoError(t, err)
	assert.False(t, started)
	assert.Equal(t, domain.OrderSLAFulfilled, e.repo.clocks[orderID].Status)
}

func TestEndOrderClock(t *testing.T) {
	ctx := context.Background()
	e := newOrderEnv(nil)
	_, err := e.uc.EndOrderClock(ctx, "nope", domain.OrderSLAFulfilled)
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)

	ended, err := e.uc.EndOrderClock(ctx, orderID, domain.OrderSLAFulfilled)
	require.NoError(t, err)
	assert.False(t, ended, "an order without a clock has none to end")

	e = newOrderEnv(nil)
	_, err = e.uc.StartOrderClock(ctx, placed("org-1"))
	require.NoError(t, err)
	*e.clock = at.Add(time.Hour)
	ended, err = e.uc.EndOrderClock(ctx, orderID, domain.OrderSLAFulfilled)
	require.NoError(t, err)
	assert.True(t, ended)
	c := e.repo.clocks[orderID]
	assert.Equal(t, domain.OrderSLAFulfilled, c.Status)
	require.NotNil(t, c.ClosedAt)
	assert.Equal(t, at.Add(time.Hour), *c.ClosedAt)

	ended, err = e.uc.EndOrderClock(ctx, orderID, domain.OrderSLACancelled)
	require.NoError(t, err)
	assert.False(t, ended)
	assert.Equal(t, domain.OrderSLAFulfilled, e.repo.clocks[orderID].Status, "final")

	for _, op := range []string{"lock", "saveClose"} {
		e := newOrderEnv(nil)
		_, err = e.uc.StartOrderClock(ctx, placed("org-1"))
		require.NoError(t, err)
		e.repo.failOn = op
		_, err = e.uc.EndOrderClock(ctx, orderID, domain.OrderSLAFulfilled)
		assert.ErrorIs(t, err, errBoom, op)
		assert.Equal(t, domain.OrderSLAOpen, e.repo.clocks[orderID].Status, op)
	}
}

func TestOrderBreachOverdue_BreachesExactlyOnce(t *testing.T) {
	ctx := context.Background()
	e := newOrderEnv(domain.OrderSLARules{"*": time.Hour})
	_, err := e.uc.StartOrderClock(ctx, placed("org-1"))
	require.NoError(t, err)

	n, err := e.uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "not due yet")

	*e.clock = at.Add(time.Hour + time.Second)
	n, err = e.uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.Len(t, e.pub.breached, 1)
	assert.Equal(t, orderID, e.pub.breached[0].OrderID)
	require.NotNil(t, e.repo.clocks[orderID].BreachedAt)
	assert.Equal(t, domain.OrderSLAOpen, e.repo.clocks[orderID].Status, "a breach is not a status change")

	*e.clock = at.Add(9 * time.Hour)
	n, err = e.uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Len(t, e.pub.breached, 1, "the event is published once")
}

func TestOrderBreachOverdue_NeverAfterFulfilmentOrCancellation(t *testing.T) {
	ctx := context.Background()
	for _, end := range []string{domain.OrderSLAFulfilled, domain.OrderSLACancelled} {
		e := newOrderEnv(domain.OrderSLARules{"*": time.Hour})
		_, err := e.uc.StartOrderClock(ctx, placed("org-1"))
		require.NoError(t, err)
		_, err = e.uc.EndOrderClock(ctx, orderID, end)
		require.NoError(t, err)

		*e.clock = at.Add(10 * time.Hour)
		n, err := e.uc.BreachOverdue(ctx)

		require.NoError(t, err)
		assert.Zero(t, n, end)
		assert.Empty(t, e.pub.breached, end)
	}
}

func TestOrderBreachOverdue_ASkippedOrChangedClockIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	e := newOrderEnv(domain.OrderSLARules{"*": time.Hour})
	_, err := e.uc.StartOrderClock(ctx, placed("org-1"))
	require.NoError(t, err)
	*e.clock = at.Add(2 * time.Hour)
	id := e.repo.clocks[orderID].ID

	e.repo.lockedByOther = map[string]bool{id: true}
	n, err := e.uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "another replica holds the row")

	e.repo.lockedByOther = nil
	e.repo.staleLock = true
	n, err = e.uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "fulfilled between the listing and the lock")
	assert.Empty(t, e.pub.breached)
}

func TestOrderBreachOverdue_Failures(t *testing.T) {
	ctx := context.Background()
	for _, op := range []string{"listOverdue", "lockOverdue", "saveBreach"} {
		e := newOrderEnv(domain.OrderSLARules{"*": time.Hour})
		_, err := e.uc.StartOrderClock(ctx, placed("org-1"))
		require.NoError(t, err)
		*e.clock = at.Add(2 * time.Hour)
		e.repo.failOn = op
		n, err := e.uc.BreachOverdue(ctx)
		assert.ErrorIs(t, err, errBoom, op)
		assert.Zero(t, n, op)
		assert.Empty(t, e.pub.breached, op)
	}

	e := newOrderEnv(domain.OrderSLARules{"*": time.Hour})
	_, err := e.uc.StartOrderClock(ctx, placed("org-1"))
	require.NoError(t, err)
	*e.clock = at.Add(2 * time.Hour)
	e.pub.fail = true
	_, err = e.uc.BreachOverdue(ctx)
	assert.ErrorIs(t, err, errBoom)
	assert.Nil(t, e.repo.clocks[orderID].BreachedAt, "no breach without its event")
}

type countMonitor struct {
	n   int
	err error
}

func (c countMonitor) BreachOverdue(context.Context) (int, error) { return c.n, c.err }

func TestMonitors_RunEveryMonitorAndJoinTheErrors(t *testing.T) {
	var m ports.SLAMonitor = usecase.Monitors{countMonitor{n: 2}, countMonitor{n: 1, err: errBoom}, countMonitor{n: 4}}
	n, err := m.BreachOverdue(context.Background())
	assert.Equal(t, 7, n, "one monitor failing does not stop the others")
	assert.ErrorIs(t, err, errBoom)

	n, err = usecase.Monitors{countMonitor{n: 1}}.BreachOverdue(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, 1, n)
}

func pendingClock(t *testing.T, e orderEnv, customer string) domain.OrderSLA {
	t.Helper()
	e.cust.err = errBoom
	started, err := e.uc.StartOrderClock(context.Background(), placed(customer))
	require.NoError(t, err, "a lookup failure is not dead-lettered, whatever its length")
	assert.False(t, started)
	e.cust.err = nil
	c, ok := e.repo.clocks[orderID]
	require.True(t, ok, "the order is kept")
	return c
}

func TestStartOrderClock_AFailedLookupKeepsTheOrderPendingAndTheMonitorRetriesIt(t *testing.T) {
	ctx := context.Background()
	e := newOrderEnv(domain.OrderSLARules{"*": 10 * time.Hour})
	c := pendingClock(t, e, "org-1")
	assert.Equal(t, domain.OrderSLAPending, c.Status)
	assert.Equal(t, at, c.PlacedAt)
	require.NotNil(t, c.NextAttemptAt)
	assert.Equal(t, at.Add(domain.OrderLookupDelay(0)), *c.NextAttemptAt)

	// not due yet: nothing is asked
	e.cust.calls = 0
	n, err := e.uc.StartPending(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Zero(t, e.cust.calls)

	// Customer Management still down at the first retry: the delay grows, the order stays
	*e.clock = at.Add(domain.OrderLookupDelay(0))
	e.cust.err = errBoom
	n, err = e.uc.StartPending(ctx)
	require.NoError(t, err, "an outage is not a tick failure")
	assert.Zero(t, n)
	c = e.repo.clocks[orderID]
	assert.Equal(t, domain.OrderSLAPending, c.Status)
	assert.Equal(t, 1, c.Attempts)
	assert.Equal(t, e.clock.Add(domain.OrderLookupDelay(1)), *c.NextAttemptAt)

	// the outage ends: the clock opens, due from the placement, not from the retry
	*e.clock = at.Add(time.Hour)
	e.cust.err = nil
	n, err = e.uc.StartPending(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	c = e.repo.clocks[orderID]
	assert.Equal(t, domain.OrderSLAOpen, c.Status)
	assert.Equal(t, at.Add(10*time.Hour), c.DueAt)
	assert.Nil(t, c.NextAttemptAt)

	// and breaches like any other clock
	*e.clock = at.Add(11 * time.Hour)
	n, err = e.uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
}

func TestStartOrderClock_ARedeliveryOfAPendingOrderAsksNobody(t *testing.T) {
	e := newOrderEnv(nil)
	pendingClock(t, e, "org-1")
	e.cust.calls = 0
	started, err := e.uc.StartOrderClock(context.Background(), placed("org-1"))
	require.NoError(t, err)
	assert.False(t, started)
	assert.Zero(t, e.cust.calls)
}

func TestStartPending_Verdicts(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		customer string
		lookup   error
		want     string
	}{
		"B2C":          {"cust-1", nil, domain.OrderSLANotB2B},
		"unknown":      {"ghost", nil, domain.OrderSLAUnclassified},
		"no type":      {"blank", nil, domain.OrderSLAUnclassified},
		"another type": {"robot", nil, domain.OrderSLAUnclassified},
	} {
		e := newOrderEnv(nil)
		e.cust.types["ghost"] = ""
		delete(e.cust.types, "ghost")
		c := pendingClock(t, e, "org-1")
		c.CustomerID = tc.customer
		e.repo.clocks[orderID] = c
		*e.clock = at.Add(time.Minute)

		n, err := e.uc.StartPending(ctx)

		require.NoError(t, err, name)
		assert.Zero(t, n, name)
		got := e.repo.clocks[orderID]
		assert.Equal(t, tc.want, got.Status, name)
		assert.NotNil(t, got.ClosedAt, name)
		assert.Nil(t, got.NextAttemptAt, name)
		assert.Empty(t, got.CustomerID, "no customer id is kept: "+name)
		n, err = e.uc.StartPending(ctx)
		require.NoError(t, err, name)
		assert.Zero(t, n, "a decided order is not asked again: "+name)
	}
}

func TestStartPending_AnEndedOrSkippedOrderIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	e := newOrderEnv(nil)
	pendingClock(t, e, "org-1")
	_, err := e.uc.EndOrderClock(ctx, orderID, domain.OrderSLACancelled)
	require.NoError(t, err)
	assert.Equal(t, domain.OrderSLACancelled, e.repo.clocks[orderID].Status, "an end event closes a pending order")
	assert.Empty(t, e.repo.clocks[orderID].CustomerID, "and drops the customer id")
	*e.clock = at.Add(time.Hour)
	e.cust.calls = 0
	n, err := e.uc.StartPending(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Zero(t, e.cust.calls)

	e = newOrderEnv(nil)
	c := pendingClock(t, e, "org-1")
	*e.clock = at.Add(time.Hour)
	e.repo.lockedByOther = map[string]bool{c.ID: true}
	n, err = e.uc.StartPending(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "another replica holds the row")
	assert.Equal(t, domain.OrderSLAPending, e.repo.clocks[orderID].Status)
}

func TestStartPending_Failures(t *testing.T) {
	ctx := context.Background()
	for _, op := range []string{"listPending", "claimPending", "lockPending", "saveClassification"} {
		e := newOrderEnv(nil)
		pendingClock(t, e, "org-1")
		*e.clock = at.Add(time.Hour)
		e.repo.failOn = op
		n, err := e.uc.StartPending(ctx)
		assert.ErrorIs(t, err, errBoom, op)
		assert.Zero(t, n, op)
		assert.Equal(t, domain.OrderSLAPending, e.repo.clocks[orderID].Status, op)
	}

	e := newOrderEnv(domain.OrderSLARules{"other": time.Hour})
	pendingClock(t, e, "org-1")
	*e.clock = at.Add(time.Hour)
	_, err := e.uc.StartPending(ctx)
	assert.Error(t, err, "no rule: the order stays pending")
	assert.Equal(t, domain.OrderSLAPending, e.repo.clocks[orderID].Status)
}

func TestPendingStarts_IsAMonitorThatBreachesNothing(t *testing.T) {
	e := newOrderEnv(nil)
	pendingClock(t, e, "org-1")
	*e.clock = at.Add(time.Hour)
	m := usecase.NewPendingStarts(e.uc)

	n, err := m.BreachOverdue(context.Background())

	require.NoError(t, err)
	assert.Zero(t, n, "it reports no breach")
	assert.Equal(t, domain.OrderSLAOpen, e.repo.clocks[orderID].Status, "but it started the clock")

	e.repo.failOn = "listPending"
	_, err = m.BreachOverdue(context.Background())
	assert.ErrorIs(t, err, errBoom)
}

// The race of out-of-order delivery: the end event is processed before the created event (on
// another replica, or while the created event's lookup is retried). The clock must never start
// for the ended order, so it cannot breach falsely.
func TestEndOrderClock_BeforeCreatedLeavesATombstoneThatStopsTheClock(t *testing.T) {
	ctx := context.Background()
	for _, end := range []string{domain.OrderSLAFulfilled, domain.OrderSLACancelled} {
		e := newOrderEnv(domain.OrderSLARules{"*": time.Hour})

		ended, err := e.uc.EndOrderClock(ctx, orderID, end)
		require.NoError(t, err)
		assert.False(t, ended, "no clock ended")
		tomb := e.repo.clocks[orderID]
		assert.Equal(t, end, tomb.Status, "the order is recorded as ended")
		assert.Empty(t, tomb.CustomerID)
		require.NotNil(t, tomb.ClosedAt)

		started, err := e.uc.StartOrderClock(ctx, placed("org-1"))
		require.NoError(t, err)
		assert.False(t, started, "the created event that arrives late starts no clock")
		assert.Equal(t, tomb, e.repo.clocks[orderID], "the tombstone stands")
		assert.Zero(t, e.cust.calls, "and nobody is asked")

		*e.clock = at.Add(10 * time.Hour)
		n, err := e.uc.BreachOverdue(ctx)
		require.NoError(t, err)
		assert.Zero(t, n, "no false breach")
		assert.Empty(t, e.pub.breached)

		// a repeated end event changes nothing
		ended, err = e.uc.EndOrderClock(ctx, orderID, end)
		require.NoError(t, err)
		assert.False(t, ended)
		assert.Equal(t, tomb, e.repo.clocks[orderID])
	}
}

func TestEndOrderClock_ACreatedEventThatWinsTheRaceIsClosedNotReplaced(t *testing.T) {
	e := newOrderEnv(domain.OrderSLARules{"*": time.Hour})
	winner, err := domain.NewOrderSLA(placed("org-1"), at, domain.OrderSLARules{"*": time.Hour})
	require.NoError(t, err)
	e.repo.racer = &winner

	ended, err := e.uc.EndOrderClock(context.Background(), orderID, domain.OrderSLAFulfilled)

	require.NoError(t, err)
	assert.True(t, ended, "the clock the other replica started is closed")
	c := e.repo.clocks[orderID]
	assert.Equal(t, winner.ID, c.ID)
	assert.Equal(t, domain.OrderSLAFulfilled, c.Status)
}

func TestEndOrderClock_TombstoneFailures(t *testing.T) {
	e := newOrderEnv(nil)
	e.repo.failOn = "create"
	_, err := e.uc.EndOrderClock(context.Background(), orderID, domain.OrderSLAFulfilled)
	assert.ErrorIs(t, err, errBoom)
	assert.Empty(t, e.repo.clocks)
}

// A held order approved by the credit review starts its clock through the same call.
func TestStartOrderClock_AReleasedHeldOrderStartsLikeAPlacedOne(t *testing.T) {
	e := newOrderEnv(nil)
	started, err := e.uc.StartOrderClock(context.Background(), domain.PlacedOrder{OrderID: orderID, SagaID: "s", CustomerID: "org-1"})
	require.NoError(t, err)
	assert.True(t, started)
}

// A pending order is claimed (its next attempt moves to the end of the lease) before the lookup, so
// another replica that lists it later finds it not due and asks nobody.
func TestStartPending_AClaimedOrderIsNotAskedByAnotherTick(t *testing.T) {
	ctx := context.Background()
	e := newOrderEnv(nil)
	pendingClock(t, e, "org-1")
	*e.clock = at.Add(time.Hour)
	var during int
	e.cust.onCall = func() {
		// what a second replica's tick does while the first one's RPC is in flight
		c := e.repo.clocks[orderID]
		require.NotNil(t, c.NextAttemptAt)
		assert.Equal(t, e.clock.Add(domain.OrderLookupClaimLease), *c.NextAttemptAt, "claimed for the lease")
		before := e.cust.calls
		n, err := e.uc.StartPending(ctx)
		require.NoError(t, err)
		assert.Zero(t, n)
		during = e.cust.calls - before
	}
	n, err := e.uc.StartPending(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Zero(t, during, "the second tick made no Customer Management call")
	assert.Equal(t, domain.OrderSLAOpen, e.repo.clocks[orderID].Status)
}

func TestStartPending_AClaimThatExpiredDuringTheLookupIsNotDecided(t *testing.T) {
	ctx := context.Background()
	e := newOrderEnv(nil)
	pendingClock(t, e, "org-1")
	*e.clock = at.Add(time.Hour)
	e.cust.onCall = func() {
		// the lease ended and another replica claimed the row again
		c := e.repo.clocks[orderID]
		later := c.NextAttemptAt.Add(time.Hour)
		c.NextAttemptAt = &later
		e.repo.clocks[orderID] = c
	}
	n, err := e.uc.StartPending(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, domain.OrderSLAPending, e.repo.clocks[orderID].Status, "the newer claim decides, not this one")
	assert.Zero(t, e.repo.clocks[orderID].Attempts)
}

// Rows are looked up one after the other and each lookup can be slow: the lease of a row starts
// when that row is claimed, not when the tick started, or the later rows of a slow tick would
// carry a lease that is already over and another replica would ask Customer Management again.
func TestStartPending_EachRowGetsAFullLeaseFromItsOwnClaim(t *testing.T) {
	ctx := context.Background()
	e := newOrderEnv(nil)
	pendingClock(t, e, "org-1")
	second := domain.NewPendingOrderSLA(domain.PlacedOrder{OrderID: "order-2", SagaID: "saga-2", CustomerID: "org-1"}, at)
	second.ID = "sla-2"
	e.repo.clocks["order-2"] = second
	*e.clock = at.Add(time.Hour)

	var calls int
	e.cust.each = func() {
		calls++
		var inFlight time.Time // the latest next attempt is the row being looked up
		for _, c := range e.repo.clocks {
			if c.NextAttemptAt != nil && c.NextAttemptAt.After(inFlight) {
				inFlight = *c.NextAttemptAt
			}
		}
		assert.Equal(t, e.clock.Add(domain.OrderLookupClaimLease), inFlight, "lookup %d holds a full lease from its claim", calls)
		*e.clock = e.clock.Add(2 * domain.OrderLookupClaimLease) // a slow lookup outlasts any lease
	}
	n, err := e.uc.StartPending(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Equal(t, 2, calls)
}
