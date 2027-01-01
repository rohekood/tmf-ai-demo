package usecase_test

import (
	"context"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
	"tmf/services/appointment/internal/usecase"
)

const (
	upperID = "0A1B2C3D-0000-4000-8000-ABCDEF012345"
	lowerID = "0a1b2c3d-0000-4000-8000-abcdef012345"
)

func eraseKeys(t *testing.T) *erasure.Keys {
	t.Helper()
	keys, err := erasure.LoadConsumerKeys(func(k string) string {
		if k == erasure.EnvAppEnv {
			return "test"
		}
		return ""
	})
	require.NoError(t, err)
	return keys
}

// fakeStore records the calls of the erase in order and fails on demand.
type fakeStore struct {
	calls   []string
	live    []string
	res     domain.ErasureResult
	erased  bool
	fail    map[string]error
	confirm []erasure.Confirmation
	// user is the user of the context of the first call: the erase must run as the system.
	user any
	// liveFn, when set, answers LiveAppointmentIDs instead of live.
	liveFn func() []string
}

func (s *fakeStore) note(ctx context.Context, name string) error {
	if s.user == nil {
		s.user = ctx.Value(rabbitmq.ContextKeyUserID)
	}
	s.calls = append(s.calls, name)
	return s.fail[name]
}

func (s *fakeStore) IsErased(ctx context.Context, id string) (bool, error) {
	return s.erased, s.note(ctx, "is-erased:"+id)
}
func (s *fakeStore) LockCustomer(ctx context.Context, id string) error {
	return s.note(ctx, "lock:"+id)
}
func (s *fakeStore) LiveAppointmentIDs(ctx context.Context, id string) ([]string, error) {
	if s.liveFn != nil {
		return s.liveFn(), s.note(ctx, "live")
	}
	return s.live, s.note(ctx, "live")
}
func (s *fakeStore) Anonymise(ctx context.Context, id, tombstone string) (domain.ErasureResult, error) {
	if !erasure.IsTombstoneID(tombstone) {
		return domain.ErasureResult{}, fmt.Errorf("not a tombstone id: %q", tombstone)
	}
	return s.res, s.note(ctx, "anonymise:"+id)
}
func (s *fakeStore) RecordErased(ctx context.Context, id string) error {
	s.erased = true
	return s.note(ctx, "record:"+id)
}
func (s *fakeStore) QueueConfirmation(ctx context.Context, c erasure.Confirmation) error {
	s.confirm = append(s.confirm, c)
	return s.note(ctx, "confirm")
}

var _ ports.ErasureStore = (*fakeStore)(nil)

// txKey marks the context of a transaction of txTM.
type txKey struct{}

// txTM is a transaction manager whose transaction is visible in the context.
type txTM struct{ fakeTM }

func (m *txTM) Run(ctx context.Context, fn func(context.Context) error) error {
	m.runs++
	return fn(context.WithValue(ctx, txKey{}, true))
}

// fakeCanceller cancels like the scheduling use case: a cancelled visit is no longer live in the store.
type fakeCanceller struct {
	ids  []string
	errs map[string]error
	// inTx records, per call, whether it ran inside a transaction of txTM.
	inTx []bool
	// store, when set, drops the visit from its live list once cancelled.
	store *fakeStore
	// after runs after each call (the id), e.g. to book a visit in the meantime.
	after func(id string)
}

func (c *fakeCanceller) CancelForErasure(ctx context.Context, id string) (*domain.Appointment, error) {
	c.ids = append(c.ids, id)
	c.inTx = append(c.inTx, ctx.Value(txKey{}) != nil)
	err := c.errs[id]
	if err == nil && c.store != nil {
		var left []string
		for _, l := range c.store.live {
			if l != id {
				left = append(left, l)
			}
		}
		c.store.live = left
	}
	if c.after != nil {
		c.after(id)
	}
	return &domain.Appointment{ID: id}, err
}

func newEraser(store *fakeStore, c *fakeCanceller, tm ports.TransactionManager, t *testing.T) *usecase.EraseCustomer {
	c.store = store
	return usecase.NewEraseCustomer(store, tm, c, eraseKeys(t), func() time.Time { return now })
}

// The erase locks the customer first, cancels the live visits, anonymises, records the ledger and
// queues the confirmation, all in one transaction, under the canonical id, as the system user.
func TestEraseCustomer_RunsTheStepsInOrderInOneTransaction(t *testing.T) {
	store := &fakeStore{live: []string{"a1", "a2"}, res: domain.ErasureResult{Cancelled: 2, Appointments: 2, WorkOrders: 2, AuditRows: 5, OutboxRows: 3}}
	canceller := &fakeCanceller{}
	tm := &fakeTM{}
	uc := newEraser(store, canceller, tm, t)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, upperID)

	require.NoError(t, uc.EraseCustomer(ctx, " "+upperID+" "))

	assert.Equal(t, []string{"lock:" + lowerID, "record:" + lowerID, "live", "lock:" + lowerID, "live", "anonymise:" + lowerID, "record:" + lowerID, "confirm"}, store.calls)
	assert.Equal(t, []string{"a1", "a2"}, canceller.ids)
	assert.Equal(t, 2, tm.runs, "the marker, then the erase")
	assert.Equal(t, "system.appointment", store.user, "a self-service deletion carries the customer's own id: the erase is the system's")
	require.Len(t, store.confirm, 1)
	c := store.confirm[0]
	assert.Equal(t, erasure.OutcomeErased, c.Outcome)
	assert.Equal(t, "appointment", c.Service)
	assert.Equal(t, eraseKeys(t).CustomerRef(lowerID), c.CustomerRef)
	assert.Equal(t, now, c.ErasedAt)
	assert.Equal(t, map[string]int64{"appointments": 2, "appointments_cancelled": 2, "work_orders": 2, "audit.logged_actions": 5, "outbox_events": 3}, c.Counts)
}

func TestEraseCustomer_NothingFoundStillConfirms(t *testing.T) {
	store := &fakeStore{}
	uc := newEraser(store, &fakeCanceller{}, &fakeTM{}, t)

	require.NoError(t, uc.EraseCustomer(context.Background(), "nobody"))

	require.Len(t, store.confirm, 1)
	assert.Equal(t, erasure.OutcomeNothingFound, store.confirm[0].Outcome)
}

// A visit whose work order is completed cannot be cancelled: it stays and is anonymised; any other
// failure of a cancel aborts the erase.
func TestEraseCustomer_CancelOutcomes(t *testing.T) {
	store := &fakeStore{live: []string{"done", "open"}, res: domain.ErasureResult{Appointments: 2, Cancelled: 1}}
	canceller := &fakeCanceller{errs: map[string]error{"done": fmt.Errorf("%w: completed", domain.ErrInvalidTransition)}}

	require.NoError(t, newEraser(store, canceller, &fakeTM{}, t).EraseCustomer(context.Background(), "c"))

	assert.EqualValues(t, 1, store.confirm[0].Counts["appointments_cancelled"], "the count is the store's, not the delivery's")

	store = &fakeStore{live: []string{"x"}}
	canceller = &fakeCanceller{errs: map[string]error{"x": domain.ErrWorkforceUnavailable}}
	err := newEraser(store, canceller, &fakeTM{}, t).EraseCustomer(context.Background(), "c")
	assert.ErrorIs(t, err, domain.ErrWorkforceUnavailable, "the message is retried")
	assert.Empty(t, store.confirm)
}

func TestEraseCustomer_FailuresAreReturned(t *testing.T) {
	for _, step := range []string{"lock:c", "live", "anonymise:c", "record:c", "confirm"} {
		t.Run(step, func(t *testing.T) {
			store := &fakeStore{fail: map[string]error{step: errBoom}}

			err := newEraser(store, &fakeCanceller{}, &fakeTM{}, t).EraseCustomer(context.Background(), "c")

			assert.ErrorIs(t, err, errBoom)
		})
	}
}

// A customer id the confirmation refuses (over 255 characters) is returned, not published.
func TestEraseCustomer_RefusesAnIdTheConfirmationCannotCarry(t *testing.T) {
	store := &fakeStore{}
	err := newEraser(store, &fakeCanceller{}, &fakeTM{}, t).EraseCustomer(context.Background(), string(make([]byte, 300)))
	assert.Error(t, err)
	assert.Empty(t, store.confirm)
}

// With the real scheduling use case: the live appointment is cancelled with its work order, the
// dispatch is withdrawn from the workforce system, and no cancel event is recorded (it would name
// the customer and wait for the erase transaction to scrub it, with the relay running meanwhile).
func TestEraseCustomer_CancelsTheVisitAndWithdrawsTheDispatch(t *testing.T) {
	uc, repo, ev, tm := setup()
	ctx := context.Background()
	a, w, err := uc.Book(ctx, ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour), CustomerID: upperID, OrderID: "po-1"})
	require.NoError(t, err)
	assert.Equal(t, lowerID, a.CustomerID, "stored under the canonical id")
	repo.wfm.calls = nil
	store := &fakeStore{res: domain.ErasureResult{Appointments: 1, Cancelled: 1}}
	store.liveFn = func() []string {
		if repo.apps[a.ID].Status == domain.AppointmentCancelled {
			return nil
		}
		return []string{a.ID}
	}

	require.NoError(t, usecase.NewEraseCustomer(store, tm, uc, eraseKeys(t), func() time.Time { return now }).EraseCustomer(ctx, lowerID))

	assert.Equal(t, []string{"cancel:" + w.ID}, repo.wfm.calls, "the dispatch is withdrawn from the workforce system")
	assert.Equal(t, domain.AppointmentCancelled, repo.apps[a.ID].Status)
	assert.NotContains(t, ev.log, "appointment-cancelled")
	assert.NotContains(t, ev.log, "workorder-cancelled")
}

// Book checks the tombstone ledger inside its transaction: an erased customer is refused and nothing
// is dispatched or stored; a booking without a customer has nothing to check; a failing guard is
// returned; without a guard nothing is checked.
func TestBook_ErasedCustomer(t *testing.T) {
	newUC := func(guard ports.ErasureGuard) (*usecase.Scheduling, *fakeRepo, *fakeEvents) {
		repo, ev := newRepo(), &fakeEvents{fail: map[string]error{}}
		opts := []usecase.Option{usecase.WithClock(func() time.Time { return now }), usecase.WithCalendar(domain.DefaultCalendar())}
		if guard != nil {
			opts = append(opts, usecase.WithErasureGuard(guard))
		}
		return usecase.New(repo, &fakeTM{}, ev, repo.wfm, opts...), repo, ev
	}
	req := ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour), CustomerID: upperID}
	ctx := context.Background()

	t.Run("erased", func(t *testing.T) {
		guard := &fakeStore{erased: true}
		uc, repo, ev := newUC(guard)
		_, _, err := uc.Book(ctx, req)
		assert.ErrorIs(t, err, domain.ErrCustomerErased)
		assert.Equal(t, []string{"is-erased:" + lowerID}, guard.calls, "checked by the canonical id")
		assert.Empty(t, repo.created)
		assert.Empty(t, repo.wfm.calls)
		assert.Empty(t, ev.log)
	})
	t.Run("not erased", func(t *testing.T) {
		uc, repo, _ := newUC(&fakeStore{})
		_, _, err := uc.Book(ctx, req)
		require.NoError(t, err)
		assert.Len(t, repo.created, 1)
	})
	t.Run("no customer", func(t *testing.T) {
		guard := &fakeStore{erased: true}
		uc, _, _ := newUC(guard)
		_, _, err := uc.Book(ctx, ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour)})
		require.NoError(t, err)
		assert.Empty(t, guard.calls)
	})
	t.Run("the guard fails", func(t *testing.T) {
		uc, repo, _ := newUC(&fakeStore{fail: map[string]error{"is-erased:" + lowerID: errBoom}})
		_, _, err := uc.Book(ctx, req)
		assert.ErrorIs(t, err, errBoom)
		assert.Empty(t, repo.created)
	})
	t.Run("no guard", func(t *testing.T) {
		uc, repo, _ := newUC(nil)
		_, _, err := uc.Book(ctx, req)
		require.NoError(t, err)
		assert.Len(t, repo.created, 1)
	})
}

// The list filter is canonical too: a customer is found by any form of its id.
func TestListAppointments_FiltersByTheCanonicalCustomerId(t *testing.T) {
	uc, repo, _, _ := setup()

	_, _, err := uc.ListAppointments(context.Background(), ports.AppointmentFilter{CustomerID: " " + upperID + " "})

	require.NoError(t, err)
	assert.Equal(t, ports.AppointmentFilter{CustomerID: lowerID}, repo.filterSeen)
}

// The workforce calls of the cancels happen before the erase transaction opens, each visit in its own
// (PR #993 review): the erase transaction, with the customer's lock, never waits for the provider, so
// a customer with many live visits cannot outlast the consumer's message timeout inside it.
func TestEraseCustomer_CancelsRunOutsideTheEraseTransaction(t *testing.T) {
	store := &fakeStore{live: []string{"a1", "a2", "a3", "a4", "a5", "a6", "a7"}, res: domain.ErasureResult{Appointments: 7, Cancelled: 7}}
	canceller := &fakeCanceller{}
	tm := &txTM{}

	require.NoError(t, newEraser(store, canceller, tm, t).EraseCustomer(context.Background(), "c"))

	assert.Len(t, canceller.ids, 7)
	assert.Equal(t, make([]bool, 7), canceller.inTx, "no cancel runs inside the erase transaction")
	assert.Equal(t, 2, tm.runs, "two transactions: the marker and the erase itself; no cancel is in one")
	assert.EqualValues(t, 7, store.confirm[0].Counts["appointments_cancelled"])
}

// A cancel that fails midway (the provider is slow or down, or the message timeout cut it off) leaves
// the visits cancelled before it cancelled, and the erase writes nothing; the redelivery cancels only
// the rest and completes, so an erase of a customer with many slow visits converges.
func TestEraseCustomer_ARetryCarriesOnWithTheRemainingVisits(t *testing.T) {
	store := &fakeStore{live: []string{"a1", "a2", "a3"}, res: domain.ErasureResult{Appointments: 3}}
	canceller := &fakeCanceller{errs: map[string]error{"a3": domain.ErrWorkforceUnavailable}}
	uc := newEraser(store, canceller, &txTM{}, t)

	err := uc.EraseCustomer(context.Background(), "c")

	assert.ErrorIs(t, err, domain.ErrWorkforceUnavailable)
	assert.Equal(t, []string{"a3"}, store.live, "the first two stay cancelled")
	assert.NotContains(t, store.calls, "anonymise:c")
	assert.Empty(t, store.confirm)

	delete(canceller.errs, "a3")
	canceller.ids = nil
	require.NoError(t, uc.EraseCustomer(context.Background(), "c"))

	assert.Equal(t, []string{"a3"}, canceller.ids, "only the remaining visit is cancelled again")
	require.Len(t, store.confirm, 1)
}

// A visit booked for the customer after the cancels and before the customer's lock is not anonymised
// with its dispatch still out: the erase fails with ErrLiveVisitAppeared (writing nothing) and the
// retry cancels it. A visit left because it is completed does not count.
func TestEraseCustomer_AVisitBookedDuringTheEraseIsCancelledByTheRetry(t *testing.T) {
	store := &fakeStore{live: []string{"a1"}, res: domain.ErasureResult{Appointments: 2}}
	canceller := &fakeCanceller{}
	canceller.after = func(id string) {
		if id == "a1" {
			store.live = append(store.live, "late")
		}
	}
	uc := newEraser(store, canceller, &txTM{}, t)

	err := uc.EraseCustomer(context.Background(), "c")

	assert.ErrorIs(t, err, usecase.ErrLiveVisitAppeared)
	assert.NotContains(t, store.calls, "anonymise:c")
	assert.Empty(t, store.confirm)

	canceller.after = nil
	require.NoError(t, uc.EraseCustomer(context.Background(), "c"))
	assert.Equal(t, []string{"a1", "late"}, canceller.ids)
	require.Len(t, store.confirm, 1)
}

func TestEraseCustomer_ACompletedVisitThatStaysLiveDoesNotBlockTheErase(t *testing.T) {
	store := &fakeStore{live: []string{"done"}, res: domain.ErasureResult{Appointments: 1}}
	canceller := &fakeCanceller{errs: map[string]error{"done": fmt.Errorf("%w: completed", domain.ErrInvalidTransition)}}

	require.NoError(t, newEraser(store, canceller, &txTM{}, t).EraseCustomer(context.Background(), "c"))

	require.Len(t, store.confirm, 1)
}

// commitFailTM fails the commit of its first transaction after the function ran: whatever the function
// wrote is restored from a snapshot of the repository, as a database would.
type commitFailTM struct {
	repo *fakeRepo
	// armed makes the next successful transaction fail its commit.
	armed bool
	// skip is how many armed transactions pass first: the ledger marker is one.
	skip int
}

func (m *commitFailTM) Run(ctx context.Context, fn func(context.Context) error) error {
	works, apps, statuses := maps.Clone(m.repo.works), maps.Clone(m.repo.apps), maps.Clone(m.repo.statuses)
	err := fn(ctx)
	if err == nil && m.armed && m.skip > 0 {
		m.skip--
		return nil
	}
	if err == nil && m.armed {
		m.armed = false
		m.repo.works, m.repo.apps, m.repo.statuses = works, apps, statuses
		return errBoom
	}
	return err
}

// The window PR #993 review named: the workforce system withdrew the job (CancelDispatch succeeded)
// and the transaction then failed to commit, so the visit is still confirmed in the database with
// its job gone. The erase returns the error, the message is redelivered, and the retry withdraws the
// job again (idempotent by work order id), commits the cancellation and completes the erase.
func TestEraseCustomer_RedeliveryConvergesAfterACommitFailureFollowingTheWorkforceCancel(t *testing.T) {
	repo, ev := newRepo(), &fakeEvents{fail: map[string]error{}}
	rtm := &commitFailTM{repo: repo}
	uc := usecase.New(repo, rtm, ev, repo.wfm, usecase.WithClock(func() time.Time { return now }),
		usecase.WithCalendar(domain.DefaultCalendar()), usecase.WithLocalCrew())
	ctx := context.Background()
	a, w, err := uc.Book(ctx, ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour), CustomerID: lowerID, OrderID: "po-1"})
	require.NoError(t, err)
	repo.wfm.calls = nil
	rtm.armed, rtm.skip = true, 1 // the marker passes, the first cancel's commit fails
	store := &fakeStore{res: domain.ErasureResult{Appointments: 1, Cancelled: 1}}
	store.liveFn = func() []string {
		if repo.apps[a.ID].Status == domain.AppointmentCancelled {
			return nil
		}
		return []string{a.ID}
	}
	eraser := usecase.NewEraseCustomer(store, rtm, uc, eraseKeys(t), func() time.Time { return now })

	err = eraser.EraseCustomer(ctx, lowerID)

	assert.ErrorIs(t, err, errBoom, "the delivery fails and the message is redelivered")
	assert.Equal(t, []string{"cancel:" + w.ID}, repo.wfm.calls, "the job was withdrawn")
	assert.NotEqual(t, domain.AppointmentCancelled, repo.apps[a.ID].Status, "but the visit is still confirmed in the database")
	assert.Empty(t, store.confirm)

	require.NoError(t, eraser.EraseCustomer(ctx, lowerID))

	assert.Equal(t, []string{"cancel:" + w.ID, "cancel:" + w.ID}, repo.wfm.calls, "the retry withdraws the job again")
	assert.Equal(t, domain.AppointmentCancelled, repo.apps[a.ID].Status)
	require.Len(t, store.confirm, 1)
	assert.EqualValues(t, 1, store.confirm[0].Counts["appointments_cancelled"])
}

// flakyLiveStore fails the second read of the live visits, the one under the customer's lock.
type flakyLiveStore struct {
	*fakeStore
	reads int
}

func (s *flakyLiveStore) LiveAppointmentIDs(ctx context.Context, id string) ([]string, error) {
	s.reads++
	if s.reads == 2 {
		return nil, errBoom
	}
	return s.fakeStore.LiveAppointmentIDs(ctx, id)
}

func TestEraseCustomer_TheRecheckOfTheLiveVisitsFailsTheErase(t *testing.T) {
	store := &flakyLiveStore{fakeStore: &fakeStore{}}
	uc := usecase.NewEraseCustomer(store, &txTM{}, &fakeCanceller{}, eraseKeys(t), func() time.Time { return now })

	err := uc.EraseCustomer(context.Background(), "c")

	assert.ErrorIs(t, err, errBoom)
	assert.Empty(t, store.confirm)
}

// Booking is refused while the erase is in flight: the customer is on the ledger (which Book reads
// under the customer's lock) before the first visit is cancelled, so a customer who keeps booking
// cannot fail the phase-2 re-check over and over until the message is dead-lettered.
func TestEraseCustomer_TheLedgerIsWrittenBeforeTheFirstCancel(t *testing.T) {
	store := &fakeStore{live: []string{"a1", "a2"}, res: domain.ErasureResult{Appointments: 2}}
	canceller := &fakeCanceller{}
	var erasedAtCancel []bool
	canceller.after = func(string) { erasedAtCancel = append(erasedAtCancel, store.erased) }

	require.NoError(t, newEraser(store, canceller, &txTM{}, t).EraseCustomer(context.Background(), "c"))

	assert.Equal(t, []bool{true, true}, erasedAtCancel)
}

// A failure of the marker is returned before anything is cancelled.
func TestEraseCustomer_AFailedMarkerCancelsNothing(t *testing.T) {
	store := &fakeStore{live: []string{"a1"}, fail: map[string]error{"record:c": errBoom}}
	canceller := &fakeCanceller{}

	err := newEraser(store, canceller, &txTM{}, t).EraseCustomer(context.Background(), "c")

	assert.ErrorIs(t, err, errBoom)
	assert.Empty(t, canceller.ids)
}

// Phase 1 starts no cancel the delivery cannot finish: with less than the margin left of the
// deadline it stops with a retryable error, after at least one cancel (so the retries progress), and
// the retry, with a fresh deadline, cancels the rest.
func TestEraseCustomer_PhaseOneStopsWhenTheDeliveryRunsOutOfTime(t *testing.T) {
	store := &fakeStore{live: []string{"a1", "a2", "a3"}, res: domain.ErasureResult{Appointments: 3, Cancelled: 3}}
	canceller := &fakeCanceller{}
	uc := newEraser(store, canceller, &txTM{}, t)
	short, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err := uc.EraseCustomer(short, "c")

	assert.ErrorIs(t, err, usecase.ErrDeliveryBudget)
	assert.Contains(t, err.Error(), "2 visits left")
	assert.Equal(t, []string{"a1"}, canceller.ids, "one cancel is always attempted, none after the budget")
	assert.Empty(t, store.confirm)

	canceller.ids = nil
	long, cancelLong := context.WithTimeout(context.Background(), time.Minute)
	defer cancelLong()
	require.NoError(t, uc.EraseCustomer(long, "c"))
	assert.Equal(t, []string{"a2", "a3"}, canceller.ids)
	require.Len(t, store.confirm, 1)
}

// The time phase 1 keeps for one more cancel follows the workforce timeout the service runs with:
// with a short one a delivery that would stop at the default margin (6 s) cancels on, with a long
// one it stops where the default would have gone on.
func TestEraseCustomer_TheCancelMarginFollowsTheWorkforceTimeout(t *testing.T) {
	assert.Equal(t, 6*time.Second, usecase.CancelMargin(usecase.DefaultWorkforceTimeout))
	assert.Equal(t, 11*time.Second, usecase.CancelMargin(10*time.Second))

	for name, tc := range map[string]struct {
		timeout, deadline time.Duration
		want              []string
	}{
		"short timeout cancels on":  {time.Second, 4 * time.Second, []string{"a1", "a2"}},
		"long timeout stops sooner": {10 * time.Second, 10 * time.Second, []string{"a1"}},
		"default":                   {usecase.DefaultWorkforceTimeout, 10 * time.Second, []string{"a1", "a2"}},
	} {
		t.Run(name, func(t *testing.T) {
			store := &fakeStore{live: []string{"a1", "a2"}, res: domain.ErasureResult{Appointments: 2, Cancelled: 2}}
			canceller := &fakeCanceller{}
			uc := newEraser(store, canceller, &txTM{}, t).WithWorkforceTimeout(tc.timeout)
			ctx, cancel := context.WithTimeout(context.Background(), tc.deadline)
			defer cancel()

			err := uc.EraseCustomer(ctx, "c")

			if len(tc.want) == 1 {
				assert.ErrorIs(t, err, usecase.ErrDeliveryBudget)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.want, canceller.ids)
		})
	}
}

// A customer with more live visits than the in-process attempts can cancel (DefaultMaxRetries + 1,
// one cancel each when the provider is slow) is dead-lettered half-erased: on the ledger (a booking
// is refused) but not anonymised, no confirmation. Replaying the dead letter (docs/ERASURE_RUNBOOK.md)
// finishes the erase: the visit left is cancelled and the confirmation queued.
func TestEraseCustomer_ADeadLetteredEraseIsFinishedByReplayingIt(t *testing.T) {
	visits := []string{"a1", "a2", "a3", "a4", "a5"}
	store := &fakeStore{live: append([]string(nil), visits...), res: domain.ErasureResult{Appointments: 5, Cancelled: 5}}
	canceller := &fakeCanceller{}
	uc := newEraser(store, canceller, &txTM{}, t)

	attempts := rabbitmq.DefaultMaxRetries + 1
	require.Less(t, attempts, len(visits))
	for i := 0; i < attempts; i++ {
		short, cancel := context.WithTimeout(context.Background(), time.Second)
		err := uc.EraseCustomer(short, "c")
		cancel()
		require.ErrorIs(t, err, usecase.ErrDeliveryBudget)
	}
	assert.Equal(t, visits[:attempts], canceller.ids, "every attempt cancels exactly one visit")
	assert.True(t, store.erased, "on the ledger: a booking is refused")
	assert.Empty(t, store.confirm, "not anonymised, nothing confirmed")
	assert.Equal(t, []string{"a5"}, store.live)

	replay, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	require.NoError(t, uc.EraseCustomer(replay, "c"))
	assert.Equal(t, visits, canceller.ids)
	require.Len(t, store.confirm, 1)
	assert.Empty(t, store.live)
}

// secondCallFails fails the second lock or ledger write: the first is the marker's, the second the
// erase transaction's.
type secondCallFails struct {
	*fakeStore
	locks, records int
	failLock       bool
}

func (s *secondCallFails) LockCustomer(ctx context.Context, id string) error {
	s.locks++
	if s.failLock && s.locks == 2 {
		return errBoom
	}
	return s.fakeStore.LockCustomer(ctx, id)
}

func (s *secondCallFails) RecordErased(ctx context.Context, id string) error {
	s.records++
	if !s.failLock && s.records == 2 {
		return errBoom
	}
	return s.fakeStore.RecordErased(ctx, id)
}

func TestEraseCustomer_TheEraseTransactionFailuresAfterTheMarkerAreReturned(t *testing.T) {
	for _, failLock := range []bool{true, false} {
		store := &secondCallFails{fakeStore: &fakeStore{}, failLock: failLock}
		uc := usecase.NewEraseCustomer(store, &txTM{}, &fakeCanceller{}, eraseKeys(t), func() time.Time { return now })

		err := uc.EraseCustomer(context.Background(), "c")

		assert.ErrorIs(t, err, errBoom)
		assert.Empty(t, store.confirm)
	}
}
