package usecase_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/assurance/internal/core/domain"
	"tmf/services/assurance/internal/usecase"
)

var (
	at      = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	errBoom = errors.New("boom")
)

// memRepo is an in-memory repository; failOn names the call that fails.
type memRepo struct {
	tickets map[string]domain.Ticket
	keys    map[string]string
	failOn  string
	locked  []bool
	// lockedByOther holds the ids another replica has locked; staleLock makes LockOverdue return
	// the ticket as resolved, as if it was resolved after the listing, to reach the use case's own
	// re-check.
	lockedByOther map[string]bool
	staleLock     bool
}

func newRepo() *memRepo {
	return &memRepo{tickets: map[string]domain.Ticket{}, keys: map[string]string{}}
}

func (r *memRepo) fail(op string) error {
	if r.failOn == op {
		return errBoom
	}
	return nil
}

func (r *memRepo) CreateTicket(_ context.Context, t domain.Ticket) (domain.Ticket, bool, error) {
	if err := r.fail("create"); err != nil {
		return domain.Ticket{}, false, err
	}
	if id, ok := r.keys[t.SourceKey]; ok && t.SourceKey != "" {
		return r.tickets[id], false, nil
	}
	r.tickets[t.ID], r.keys[t.SourceKey] = t, t.ID
	return t, true, nil
}

func (r *memRepo) FindTicket(_ context.Context, id string, forUpdate bool) (domain.Ticket, error) {
	r.locked = append(r.locked, forUpdate)
	if err := r.fail("find"); err != nil {
		return domain.Ticket{}, err
	}
	t, ok := r.tickets[id]
	if !ok {
		return domain.Ticket{}, domain.ErrNotFound
	}
	return t, nil
}

func (r *memRepo) SaveTransition(_ context.Context, t domain.Ticket) error {
	if err := r.fail("save"); err != nil {
		return err
	}
	r.tickets[t.ID] = t
	return nil
}

func (r *memRepo) ListTickets(_ context.Context, f domain.TicketFilter) ([]domain.Ticket, int64, error) {
	if err := r.fail("list"); err != nil {
		return nil, 0, err
	}
	var out []domain.Ticket
	for _, t := range r.tickets {
		if (f.Status == "" || f.Status == t.Status) && (f.CustomerID == "" || f.CustomerID == t.CustomerID) {
			out = append(out, t)
		}
	}
	return out, int64(len(out)), nil
}

func (r *memRepo) ListOverdue(_ context.Context, now time.Time, limit int) ([]string, error) {
	if err := r.fail("listOverdue"); err != nil {
		return nil, err
	}
	var ids []string
	for id, t := range r.tickets {
		open := t.Status == domain.StatusAcknowledged || t.Status == domain.StatusInProgress
		if open && t.ExpectedResolutionDate != nil && t.ExpectedResolutionDate.Before(now) && t.SLABreachedAt == nil && len(ids) < limit {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (r *memRepo) LockOverdue(_ context.Context, id string, now time.Time) (domain.Ticket, error) {
	if err := r.fail("lockOverdue"); err != nil {
		return domain.Ticket{}, err
	}
	if r.lockedByOther[id] {
		return domain.Ticket{}, domain.ErrNotFound
	}
	if r.staleLock {
		t := r.tickets[id]
		t.Status = domain.StatusResolved
		return t, nil
	}
	ids, _ := r.ListOverdue(context.Background(), now, 1000)
	for _, o := range ids {
		if o == id {
			return r.tickets[id], nil
		}
	}
	return domain.Ticket{}, domain.ErrNotFound
}

func (r *memRepo) SaveBreach(_ context.Context, t domain.Ticket) error {
	if err := r.fail("saveBreach"); err != nil {
		return err
	}
	r.tickets[t.ID] = t
	return nil
}

// tx counts the units of work and mirrors the rollback: a failed unit leaves no trace.
type tx struct {
	repo *memRepo
	runs int
}

func (m *tx) Run(ctx context.Context, fn func(context.Context) error) error {
	m.runs++
	snapshot := map[string]domain.Ticket{}
	for k, v := range m.repo.tickets {
		snapshot[k] = v
	}
	if err := fn(ctx); err != nil {
		m.repo.tickets = snapshot
		return err
	}
	return nil
}

type pub struct {
	created, resolved, breached []domain.Ticket
	failOn                      string
}

func (p *pub) PublishCreated(_ context.Context, t domain.Ticket) error {
	if p.failOn == "created" {
		return errBoom
	}
	p.created = append(p.created, t)
	return nil
}

func (p *pub) PublishResolved(_ context.Context, t domain.Ticket) error {
	if p.failOn == "resolved" {
		return errBoom
	}
	p.resolved = append(p.resolved, t)
	return nil
}

func (p *pub) PublishSLABreached(_ context.Context, t domain.Ticket) error {
	if p.failOn == "breached" {
		return errBoom
	}
	p.breached = append(p.breached, t)
	return nil
}

func setup() (*usecase.Service, *memRepo, *tx, *pub) {
	repo, p := newRepo(), &pub{}
	m := &tx{repo: repo}
	return usecase.New(repo, m, p, usecase.WithClock(func() time.Time { return at })), repo, m, p
}

func failedOrder(id string) domain.TicketRequest {
	r, err := domain.FailedServiceOrder{ID: id, ExternalID: "po-1", Reason: "x"}.Request()
	if err != nil {
		panic(err)
	}
	return r
}

func TestOpenTicket_StoresItAndAnnouncesItOnce(t *testing.T) {
	uc, repo, _, p := setup()

	tk, created, err := uc.OpenTicket(context.Background(), failedOrder("so-1"))
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, domain.StatusAcknowledged, tk.Status)
	assert.Equal(t, at, tk.CreatedAt)
	assert.Equal(t, []domain.Ticket{tk}, p.created)

	again, created, err := uc.OpenTicket(context.Background(), failedOrder("so-1"))
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, tk, again)
	assert.Len(t, p.created, 1, "a redelivered event announces nothing")
	assert.Len(t, repo.tickets, 1)

	_, created, err = uc.OpenTicket(context.Background(), failedOrder("so-2"))
	require.NoError(t, err)
	assert.True(t, created, "another service order is another ticket")
}

func TestOpenTicket_Failures(t *testing.T) {
	uc, _, _, _ := setup()
	_, _, err := uc.OpenTicket(context.Background(), domain.TicketRequest{})
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)

	uc, repo, _, _ := setup()
	repo.failOn = "create"
	_, _, err = uc.OpenTicket(context.Background(), failedOrder("so-1"))
	assert.ErrorIs(t, err, errBoom)

	uc, repo, _, p := setup()
	p.failOn = "created"
	_, _, err = uc.OpenTicket(context.Background(), failedOrder("so-1"))
	assert.ErrorIs(t, err, errBoom)
	assert.Empty(t, repo.tickets, "no ticket without its event")
}

func open(t *testing.T, uc *usecase.Service) domain.Ticket {
	t.Helper()
	tk, _, err := uc.OpenTicket(context.Background(), failedOrder("so-1"))
	require.NoError(t, err)
	return tk
}

func TestTransition_ResolvingAnnouncesTheResolutionOnce(t *testing.T) {
	uc, repo, _, p := setup()
	tk := open(t, uc)

	got, err := uc.Transition(context.Background(), domain.TransitionRequest{ID: tk.ID, To: domain.StatusInProgress, Reason: "on it"})
	require.NoError(t, err)
	assert.Equal(t, domain.StatusInProgress, got.Status)
	assert.Empty(t, p.resolved, "only a resolution is announced")

	got, err = uc.Transition(context.Background(), domain.TransitionRequest{ID: tk.ID, To: domain.StatusResolved, Resolution: "fixed", ResolutionCode: "retry"})
	require.NoError(t, err)
	require.Len(t, p.resolved, 1)
	assert.Equal(t, got, p.resolved[0])
	assert.Equal(t, "fixed", repo.tickets[tk.ID].Resolution)
	assert.Equal(t, []bool{true, true}, repo.locked, "the ticket is read under its row lock")

	got, err = uc.Transition(context.Background(), domain.TransitionRequest{ID: tk.ID, To: domain.StatusResolved, Resolution: "fixed again"})
	require.NoError(t, err)
	assert.Equal(t, "fixed", got.Resolution, "a repeated resolution changes nothing")
	assert.Len(t, p.resolved, 1, "and resumes the process only once")

	_, err = uc.Transition(context.Background(), domain.TransitionRequest{ID: tk.ID, To: domain.StatusClosed})
	require.NoError(t, err)
	assert.Len(t, p.resolved, 1)
}

func TestTransition_Failures(t *testing.T) {
	ctx := context.Background()
	uc, _, _, _ := setup()
	_, err := uc.Transition(ctx, domain.TransitionRequest{})
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)

	const ghost = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	_, err = uc.Transition(ctx, domain.TransitionRequest{ID: ghost, To: domain.StatusClosed})
	assert.ErrorIs(t, err, domain.ErrNotFound)

	tk := open(t, uc)
	_, err = uc.Transition(ctx, domain.TransitionRequest{ID: tk.ID, To: domain.StatusClosed})
	assert.ErrorIs(t, err, domain.ErrInvalidTransition, "closing needs a resolution first")

	uc, repo, _, _ := setup()
	tk = open(t, uc)
	repo.failOn = "save"
	_, err = uc.Transition(ctx, domain.TransitionRequest{ID: tk.ID, To: domain.StatusInProgress})
	assert.ErrorIs(t, err, errBoom)

	uc, repo, _, p := setup()
	tk = open(t, uc)
	p.failOn = "resolved"
	repo.failOn = ""
	_, err = uc.Transition(ctx, domain.TransitionRequest{ID: tk.ID, To: domain.StatusResolved, Resolution: "x"})
	assert.ErrorIs(t, err, errBoom)
	assert.Equal(t, domain.StatusAcknowledged, repo.tickets[tk.ID].Status, "no resolution without its event")
}

func TestGetAndList(t *testing.T) {
	uc, repo, _, _ := setup()
	tk := open(t, uc)

	got, err := uc.GetTicket(context.Background(), tk.ID)
	require.NoError(t, err)
	assert.Equal(t, tk, got)
	assert.Equal(t, []bool{false}, repo.locked, "a read takes no lock")

	list, total, err := uc.ListTickets(context.Background(), domain.TicketFilter{Status: domain.StatusAcknowledged})
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	assert.Len(t, list, 1)

	repo.failOn = "list"
	_, _, err = uc.ListTickets(context.Background(), domain.TicketFilter{})
	assert.ErrorIs(t, err, errBoom)
}

func TestNew_DefaultsToTheRealClock(t *testing.T) {
	repo := newRepo()
	uc := usecase.New(repo, &tx{repo: repo}, &pub{})

	tk, _, err := uc.OpenTicket(context.Background(), failedOrder("so-1"))

	require.NoError(t, err)
	assert.WithinDuration(t, time.Now(), tk.CreatedAt, time.Minute)
}

func TestTransition_CreditReviewResolvedWithATypoIsRefusedAndAnnouncesNothing(t *testing.T) {
	uc, repo, _, p := setup()
	r := failedOrder("so-1")
	r.Source, r.SourceKey, r.OrderID = domain.SourceOrderHeld, "order:o-1:held", "o-1"
	tk, _, err := uc.OpenTicket(context.Background(), r)
	require.NoError(t, err)
	announced := len(p.resolved)

	_, err = uc.Transition(context.Background(), domain.TransitionRequest{ID: tk.ID, To: domain.StatusResolved, Resolution: "ok", ResolutionCode: "Approved"})

	require.ErrorIs(t, err, domain.ErrInvalidRequest)
	assert.Equal(t, domain.StatusAcknowledged, repo.tickets[tk.ID].Status)
	assert.Len(t, p.resolved, announced, "no resolution is announced, so Order Management is not told")

	_, err = uc.Transition(context.Background(), domain.TransitionRequest{ID: tk.ID, To: domain.StatusResolved, Resolution: "ok", ResolutionCode: "approved"})
	require.NoError(t, err)
	assert.Len(t, p.resolved, announced+1)
}
