package usecase_test

import (
	"context"
	"fmt"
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
	return s.live, s.note(ctx, "live")
}
func (s *fakeStore) Anonymise(ctx context.Context, id, tombstone string) (domain.ErasureResult, error) {
	if !erasure.IsTombstoneID(tombstone) {
		return domain.ErasureResult{}, fmt.Errorf("not a tombstone id: %q", tombstone)
	}
	return s.res, s.note(ctx, "anonymise:"+id)
}
func (s *fakeStore) RecordErased(ctx context.Context, id string) error {
	return s.note(ctx, "record:"+id)
}
func (s *fakeStore) QueueConfirmation(ctx context.Context, c erasure.Confirmation) error {
	s.confirm = append(s.confirm, c)
	return s.note(ctx, "confirm")
}

var _ ports.ErasureStore = (*fakeStore)(nil)

type fakeCanceller struct {
	ids  []string
	errs map[string]error
}

func (c *fakeCanceller) Cancel(_ context.Context, id string) (*domain.Appointment, error) {
	c.ids = append(c.ids, id)
	return &domain.Appointment{ID: id}, c.errs[id]
}

func newEraser(store *fakeStore, c *fakeCanceller, tm ports.TransactionManager, t *testing.T) *usecase.EraseCustomer {
	return usecase.NewEraseCustomer(store, tm, c, eraseKeys(t), func() time.Time { return now })
}

// The erase locks the customer first, cancels the live visits, anonymises, records the ledger and
// queues the confirmation, all in one transaction, under the canonical id, as the system user.
func TestEraseCustomer_RunsTheStepsInOrderInOneTransaction(t *testing.T) {
	store := &fakeStore{live: []string{"a1", "a2"}, res: domain.ErasureResult{Appointments: 2, WorkOrders: 2, AuditRows: 5, OutboxRows: 3}}
	canceller := &fakeCanceller{}
	tm := &fakeTM{}
	uc := newEraser(store, canceller, tm, t)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, upperID)

	require.NoError(t, uc.EraseCustomer(ctx, " "+upperID+" "))

	assert.Equal(t, []string{"lock:" + lowerID, "live", "anonymise:" + lowerID, "record:" + lowerID, "confirm"}, store.calls)
	assert.Equal(t, []string{"a1", "a2"}, canceller.ids)
	assert.Equal(t, 1, tm.runs)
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
	store := &fakeStore{live: []string{"done", "open"}, res: domain.ErasureResult{Appointments: 2}}
	canceller := &fakeCanceller{errs: map[string]error{"done": fmt.Errorf("%w: completed", domain.ErrInvalidTransition)}}

	require.NoError(t, newEraser(store, canceller, &fakeTM{}, t).EraseCustomer(context.Background(), "c"))

	assert.EqualValues(t, 1, store.confirm[0].Counts["appointments_cancelled"], "only the one cancelled counts")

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
// dispatch is withdrawn from the workforce system, and the events carry the system user.
func TestEraseCustomer_CancelsTheVisitAndWithdrawsTheDispatch(t *testing.T) {
	uc, repo, ev, tm := setup()
	ctx := context.Background()
	a, w, err := uc.Book(ctx, ports.BookingRequest{Start: tue10, End: tue10.Add(2 * time.Hour), CustomerID: upperID, OrderID: "po-1"})
	require.NoError(t, err)
	assert.Equal(t, lowerID, a.CustomerID, "stored under the canonical id")
	repo.wfm.calls = nil
	store := &fakeStore{live: []string{a.ID}, res: domain.ErasureResult{Appointments: 1}}

	require.NoError(t, usecase.NewEraseCustomer(store, tm, uc, eraseKeys(t), func() time.Time { return now }).EraseCustomer(ctx, lowerID))

	assert.Equal(t, []string{"cancel:" + w.ID}, repo.wfm.calls, "the dispatch is withdrawn from the workforce system")
	assert.Contains(t, ev.log, "appointment-cancelled")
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
