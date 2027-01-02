package usecase_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/assurance/internal/core/domain"
	"tmf/services/assurance/internal/usecase"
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
	res     domain.ErasureResult
	erased  bool
	fail    map[string]error
	confirm []erasure.Confirmation
	// user is the user of the context of the first call: the erase must run as the system.
	user any
	// tombstone is what Anonymise was given.
	tombstone string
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

func (s *fakeStore) Anonymise(ctx context.Context, id, tombstone string) (domain.ErasureResult, error) {
	s.tombstone = tombstone
	return s.res, s.note(ctx, "anonymise:"+id)
}

func (s *fakeStore) RecordErased(ctx context.Context, id string) error {
	return s.note(ctx, "record:"+id)
}

func (s *fakeStore) QueueConfirmation(ctx context.Context, c erasure.Confirmation) error {
	s.confirm = append(s.confirm, c)
	return s.note(ctx, "queue")
}

func newEraser(t *testing.T, store *fakeStore) *usecase.EraseCustomer {
	t.Helper()
	repo := newRepo()
	return usecase.NewEraseCustomer(store, &tx{repo: repo}, eraseKeys(t), func() time.Time { return at })
}

// The erase locks the customer, anonymises, records the tombstone and queues the confirmation, in
// that order, as the system user whatever user the message carried, and under the canonical id.
func TestEraseCustomer_RunsTheStepsInOrderAsTheSystemUser(t *testing.T) {
	store := &fakeStore{res: domain.ErasureResult{Tickets: 2, AuditRows: 5, OutboxRows: 1}}
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, upperID)

	require.NoError(t, newEraser(t, store).EraseCustomer(ctx, upperID))

	assert.Equal(t, []string{"lock:" + lowerID, "anonymise:" + lowerID, "record:" + lowerID, "queue"}, store.calls)
	assert.Equal(t, "system.assurance", store.user, "the erase's own writes are not attributed to the customer")
	assert.True(t, erasure.IsTombstoneID(store.tombstone))
	require.Len(t, store.confirm, 1)
	c := store.confirm[0]
	assert.Equal(t, erasure.OutcomeErased, c.Outcome)
	assert.Equal(t, "assurance", c.Service)
	assert.Equal(t, map[string]int64{"trouble_tickets": 2, "audit.logged_actions": 5, "outbox_events": 1}, c.Counts)
}

func TestEraseCustomer_NothingFoundStillConfirms(t *testing.T) {
	store := &fakeStore{}

	require.NoError(t, newEraser(t, store).EraseCustomer(context.Background(), "nobody"))

	require.Len(t, store.confirm, 1)
	assert.Equal(t, erasure.OutcomeNothingFound, store.confirm[0].Outcome)
	assert.Contains(t, store.calls, "record:nobody", "the ledger still gets the customer: a late ticket must not recreate it")
}

func TestEraseCustomer_AFailedStepIsReturnedAndStopsTheRest(t *testing.T) {
	for i, step := range []string{"lock:c", "anonymise:c", "record:c", "queue"} {
		t.Run(step, func(t *testing.T) {
			store := &fakeStore{fail: map[string]error{step: errBoom}}
			err := newEraser(t, store).EraseCustomer(context.Background(), "c")
			require.ErrorIs(t, err, errBoom)
			assert.Len(t, store.calls, i+1)
		})
	}
}

func TestEraseCustomer_AnInvalidConfirmationIsReturned(t *testing.T) {
	// An id over the limit makes the confirmation invalid.
	long := make([]byte, 300)
	for i := range long {
		long[i] = 'a'
	}
	store := &fakeStore{}
	err := newEraser(t, store).EraseCustomer(context.Background(), string(long))
	require.Error(t, err)
	assert.Empty(t, store.confirm)
}

// A ticket for a customer whose erase has run: a manual one is refused, the ticket of an event is
// stored as the erase leaves one (tombstone id, no free text) so the operators still work it.
func TestOpenTicket_ForAnErasedCustomer(t *testing.T) {
	newService := func(store *fakeStore) (*usecase.Service, *memRepo, *pub) {
		repo, p := newRepo(), &pub{}
		return usecase.New(repo, &tx{repo: repo}, p, usecase.WithClock(func() time.Time { return at }), usecase.WithErasureGuard(store)), repo, p
	}
	held := func(customer string) domain.TicketRequest {
		r, err := domain.HeldOrder{OrderID: "o-1", SagaID: "s-1", CustomerID: customer, Reasons: []string{"arrears"}}.Request()
		require.NoError(t, err)
		return r
	}
	manualFor := func(customer string) domain.TicketRequest {
		return domain.TicketRequest{Name: "Jane Doe rang", Severity: domain.SeverityMinor, TicketType: domain.TypeGeneral, Source: domain.SourceManual, CustomerID: customer}
	}

	t.Run("a manual ticket is refused and stores nothing", func(t *testing.T) {
		uc, repo, p := newService(&fakeStore{erased: true})
		_, _, err := uc.OpenTicket(context.Background(), manualFor(upperID))
		assert.ErrorIs(t, err, domain.ErrCustomerErased)
		assert.Empty(t, repo.tickets)
		assert.Empty(t, p.created)
	})
	t.Run("the ticket of an event is stored anonymised and announced without the customer", func(t *testing.T) {
		uc, repo, p := newService(&fakeStore{erased: true})
		tk, created, err := uc.OpenTicket(context.Background(), held(lowerID))
		require.NoError(t, err)
		assert.True(t, created)
		assert.True(t, erasure.IsTombstoneID(tk.CustomerID))
		assert.Empty(t, tk.Name)
		assert.Empty(t, tk.Description)
		assert.Equal(t, "o-1", tk.OrderID, "the ticket still names its order: it is the work item")
		assert.Equal(t, []domain.Ticket{tk}, p.created)
		assert.Equal(t, tk, repo.tickets[tk.ID])
	})
	t.Run("a customer who was not erased gets the ticket as before, under the canonical id", func(t *testing.T) {
		store := &fakeStore{}
		uc, _, _ := newService(store)
		tk, _, err := uc.OpenTicket(context.Background(), manualFor(upperID))
		require.NoError(t, err)
		assert.Equal(t, lowerID, tk.CustomerID)
		assert.Equal(t, "Jane Doe rang", tk.Name)
		assert.Equal(t, []string{"is-erased:" + lowerID}, store.calls)
	})
	t.Run("a ticket without a customer is not checked", func(t *testing.T) {
		store := &fakeStore{erased: true}
		uc, _, _ := newService(store)
		_, _, err := uc.OpenTicket(context.Background(), manualFor(""))
		require.NoError(t, err)
		assert.Empty(t, store.calls)
	})
	t.Run("a failed check is returned and stores nothing", func(t *testing.T) {
		uc, repo, _ := newService(&fakeStore{fail: map[string]error{"is-erased:" + lowerID: errBoom}})
		_, _, err := uc.OpenTicket(context.Background(), manualFor(lowerID))
		assert.ErrorIs(t, err, errBoom)
		assert.Empty(t, repo.tickets)
	})
}

// A listing by a customer id in any form of a uuid finds the tickets stored under the canonical one.
func TestListTickets_ByTheCustomerInAnyFormOfItsId(t *testing.T) {
	uc, _, _, _ := setup()
	_, _, err := uc.OpenTicket(context.Background(), domain.TicketRequest{Name: "n", Severity: domain.SeverityMinor, TicketType: domain.TypeGeneral, Source: domain.SourceManual, CustomerID: upperID})
	require.NoError(t, err)

	_, total, err := uc.ListTickets(context.Background(), domain.TicketFilter{CustomerID: upperID})

	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
}
