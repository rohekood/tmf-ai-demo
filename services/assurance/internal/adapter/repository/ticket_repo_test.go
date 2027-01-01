package repository_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/assurance/internal/adapter/repository"
	"tmf/services/assurance/internal/core/domain"
)

var t0 = time.Date(2026, 12, 28, 9, 0, 0, 123456000, time.UTC)

func manual(name string) domain.TicketRequest {
	return domain.TicketRequest{Name: name, Severity: domain.SeverityMinor, TicketType: domain.TypeGeneral, Source: domain.SourceManual}
}

func keyed(key string) domain.TicketRequest {
	r := manual("keyed " + key)
	r.Source, r.SourceKey, r.OrderID, r.ServiceOrderID, r.CustomerID = domain.SourceOrderHeld, key, "o-"+key, "so-"+key, "c-"+key
	return r
}

func create(t *testing.T, repo *repository.Repo, _ *gorm.DB, tm *repository.GormTransactionManager, tk domain.Ticket) (domain.Ticket, bool) {
	t.Helper()
	var stored domain.Ticket
	var inserted bool
	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error {
		var err error
		stored, inserted, err = repo.CreateTicket(ctx, tk)
		return err
	}))
	return stored, inserted
}

func TestCreateAndFindTicket_RoundTrips(t *testing.T) {
	db := newDB(t)
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)
	tk := domain.NewTicket(keyed("k1"), t0)

	stored, inserted := create(t, repo, db, tm, tk)
	require.True(t, inserted)
	assert.Equal(t, tk, stored)

	got, err := repo.FindTicket(context.Background(), tk.ID, false)
	require.NoError(t, err)
	assert.Equal(t, tk, got)
	assert.Nil(t, got.ResolvedAt)
}

// A compensation alert ticket (source compensationAlert) is stored and a repeated alert id
// stores nothing new: the database accepts the source and the partial unique index holds.
func TestCreateTicket_ACompensationAlertIsStoredOnceAndRepeatedAlertsStoreNothing(t *testing.T) {
	db := newDB(t)
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)
	req, err := domain.CompensationAlert{ID: "comp-1", Exception: "deactivationFailed", Message: "boom", ServiceOrderID: "so-1", ServiceOrderItemID: "i-1", ActivationExternalID: "act-1"}.Request()
	require.NoError(t, err)

	first, inserted := create(t, repo, db, tm, domain.NewTicket(req, t0))
	require.True(t, inserted)
	assert.Equal(t, domain.SourceCompensationAlert, first.Source)
	second, inserted := create(t, repo, db, tm, domain.NewTicket(req, t0.Add(time.Hour)))
	assert.False(t, inserted)
	assert.Equal(t, first, second)
}

func TestCreateTicket_ARepeatedSourceKeyStoresNothingNew(t *testing.T) {
	db := newDB(t)
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)
	first, _ := create(t, repo, db, tm, domain.NewTicket(keyed("dup"), t0))

	second, inserted := create(t, repo, db, tm, domain.NewTicket(keyed("dup"), t0.Add(time.Hour)))

	assert.False(t, inserted)
	assert.Equal(t, first, second, "the stored ticket is returned")
	_, total, err := repo.ListTickets(context.Background(), domain.TicketFilter{Limit: 10})
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
}

func TestCreateTicket_ManualTicketsHaveNoKeyAndAreAlwaysStored(t *testing.T) {
	db := newDB(t)
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)

	_, a := create(t, repo, db, tm, domain.NewTicket(manual("a"), t0))
	_, b := create(t, repo, db, tm, domain.NewTicket(manual("a"), t0))

	assert.True(t, a && b)
}

func TestCreateTicket_ConcurrentSameKeyInsertsOnce(t *testing.T) {
	db := newDB(t)
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)
	var wg sync.WaitGroup
	results := make([]bool, 6)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, results[i] = create(t, repo, db, tm, domain.NewTicket(keyed("race"), t0))
		}()
	}
	wg.Wait()

	inserted := 0
	for _, ok := range results {
		if ok {
			inserted++
		}
	}
	assert.Equal(t, 1, inserted)
}

func TestCreateTicket_Failures(t *testing.T) {
	db := newDB(t)
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)

	_, _, err := repo.CreateTicket(context.Background(), domain.NewTicket(manual("x"), t0))
	assert.ErrorIs(t, err, repository.ErrNoTransaction)

	// A status the check constraint refuses is a plain error.
	bad := domain.NewTicket(manual("x"), t0)
	bad.Status = "bogus"
	err = tm.Run(context.Background(), func(ctx context.Context) error { _, _, err := repo.CreateTicket(ctx, bad); return err })
	assert.Error(t, err)
}

func TestCreateTicket_ReadBackFailureIsReported(t *testing.T) {
	db := newDB(t)
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)
	create(t, repo, db, tm, domain.NewTicket(keyed("rb"), t0))
	boom := failOn(db, "query", "trouble_tickets")

	err := tm.Run(context.Background(), func(ctx context.Context) error {
		_, _, err := repo.CreateTicket(ctx, domain.NewTicket(keyed("rb"), t0))
		return err
	})

	assert.ErrorIs(t, err, boom)
}

func TestFindTicket_NotFoundAndFailure(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)

	_, err := repo.FindTicket(context.Background(), "00000000-0000-4000-8000-000000000000", false)
	assert.ErrorIs(t, err, domain.ErrNotFound)

	boom := failOn(db, "query", "trouble_tickets")
	_, err = repo.FindTicket(context.Background(), "00000000-0000-4000-8000-000000000000", false)
	assert.ErrorIs(t, err, boom)
}

func TestSaveTransition_StoresTheResolution(t *testing.T) {
	db := newDB(t)
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)
	tk, _ := create(t, repo, db, tm, domain.NewTicket(keyed("res"), t0))
	_, err := tk.Transition(domain.StatusResolved, domain.TransitionRequest{Reason: "why", Resolution: "fixed", ResolutionCode: "approved"}, t0.Add(time.Minute))
	require.NoError(t, err)

	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error { return repo.SaveTransition(ctx, tk) }))

	got, err := repo.FindTicket(context.Background(), tk.ID, false)
	require.NoError(t, err)
	assert.Equal(t, tk, got)
	require.NotNil(t, got.ResolvedAt)
	assert.Equal(t, "fixed", got.Resolution)
}

func TestSaveTransition_Failures(t *testing.T) {
	db := newDB(t)
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)

	assert.ErrorIs(t, repo.SaveTransition(context.Background(), domain.Ticket{}), repository.ErrNoTransaction)

	err := tm.Run(context.Background(), func(ctx context.Context) error {
		return repo.SaveTransition(ctx, domain.NewTicket(manual("ghost"), t0))
	})
	assert.ErrorIs(t, err, domain.ErrNotFound)

	boom := failOn(db, "update", "trouble_tickets")
	err = tm.Run(context.Background(), func(ctx context.Context) error {
		return repo.SaveTransition(ctx, domain.NewTicket(manual("ghost"), t0))
	})
	assert.ErrorIs(t, err, boom)
}

func TestFindTicket_ForUpdateLocksTheRow(t *testing.T) {
	db := newDB(t)
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)
	tk, _ := create(t, repo, db, tm, domain.NewTicket(manual("lock"), t0))

	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error {
		_, err := repo.FindTicket(ctx, tk.ID, true)
		return err
	}))
}

func TestListTickets_FiltersPagesAndOrders(t *testing.T) {
	db := newDB(t)
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)
	a := domain.NewTicket(keyed("a"), t0)
	b := domain.NewTicket(keyed("b"), t0.Add(time.Minute))
	c := domain.NewTicket(manual("c"), t0.Add(2*time.Minute))
	c.Status = domain.StatusInProgress
	for _, tk := range []domain.Ticket{a, b, c} {
		create(t, repo, db, tm, tk)
	}
	ctx := context.Background()
	ids := func(ts []domain.Ticket) []string {
		out := make([]string, len(ts))
		for i, tk := range ts {
			out[i] = tk.ID
		}
		return out
	}

	all, total, err := repo.ListTickets(ctx, domain.TicketFilter{Limit: 10})
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)
	assert.Equal(t, []string{c.ID, b.ID, a.ID}, ids(all), "newest first")

	page, total, err := repo.ListTickets(ctx, domain.TicketFilter{Offset: 1, Limit: 1})
	require.NoError(t, err)
	assert.EqualValues(t, 3, total, "the total ignores the page")
	assert.Equal(t, []string{b.ID}, ids(page))

	for name, f := range map[string]domain.TicketFilter{
		"status":        {Status: domain.StatusInProgress},
		"source":        {Source: domain.SourceManual},
		"order":         {OrderID: "o-b"},
		"service order": {ServiceOrderID: "so-b"},
		"customer":      {CustomerID: "c-b"},
	} {
		f.Limit = 10
		got, n, err := repo.ListTickets(ctx, f)
		require.NoError(t, err, name)
		assert.EqualValues(t, 1, n, name)
		require.Len(t, got, 1, name)
	}
	none, n, err := repo.ListTickets(ctx, domain.TicketFilter{Status: domain.StatusClosed, Limit: 10})
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Empty(t, none)
	assert.NotNil(t, none)
}

func TestListTickets_Failures(t *testing.T) {
	t.Run("count", func(t *testing.T) {
		db := newDB(t)
		repo := repository.NewRepo(db)
		boom := failOn(db, "query", "trouble_tickets")
		_, _, err := repo.ListTickets(context.Background(), domain.TicketFilter{Limit: 1})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("page", func(t *testing.T) {
		db := newDB(t)
		repo := repository.NewRepo(db)
		n := 0
		_ = db.Callback().Query().Before("gorm:query").Register("fail-second", func(tx *gorm.DB) {
			if n++; n == 2 {
				_ = tx.AddError(assert.AnError)
			}
		})
		_, _, err := repo.ListTickets(context.Background(), domain.TicketFilter{Limit: 1})
		assert.ErrorIs(t, err, assert.AnError)
	})
}

func TestTicketModel_ResolvedAtIsUTC(t *testing.T) {
	loc := time.FixedZone("x", 3600)
	at := time.Date(2026, 1, 1, 10, 0, 0, 0, loc)
	m := repository.TicketModel{ResolvedAt: &at}
	got := m.ToDomain()
	require.NotNil(t, got.ResolvedAt)
	assert.Equal(t, time.UTC, got.ResolvedAt.Location())
}

// clocked is a stored ticket with a due date.
func clocked(t *testing.T, repo *repository.Repo, db *gorm.DB, tm *repository.GormTransactionManager, name string, due time.Time) domain.Ticket {
	t.Helper()
	tk := domain.NewTicket(manual(name), t0)
	tk.ExpectedResolutionDate = &due
	stored, _ := create(t, repo, db, tm, tk)
	return stored
}

func TestSLAColumns_RoundTrip(t *testing.T) {
	db := newDB(t)
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)
	due := t0.Add(time.Hour)
	tk := clocked(t, repo, db, tm, "clock", due)
	breached := t0.Add(2 * time.Hour)
	tk.SLABreachedAt = &breached

	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error { return repo.SaveBreach(ctx, tk) }))

	got, err := repo.FindTicket(context.Background(), tk.ID, false)
	require.NoError(t, err)
	assert.Equal(t, tk, got)
	assert.Equal(t, due, *got.ExpectedResolutionDate)
	assert.Equal(t, breached, *got.SLABreachedAt)
	assert.Equal(t, t0, got.UpdatedAt, "a breach is not a status change")
}

func TestListOverdue_OnlyOpenUnmarkedTicketsPastTheirDueDateOldestFirst(t *testing.T) {
	db := newDB(t)
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)
	now := t0.Add(10 * time.Hour)
	late := clocked(t, repo, db, tm, "late", now.Add(-time.Hour))
	later := clocked(t, repo, db, tm, "later", now.Add(-2*time.Hour))
	clocked(t, repo, db, tm, "notDue", now.Add(time.Hour))
	create(t, repo, db, tm, domain.NewTicket(manual("noClock"), t0))
	marked := clocked(t, repo, db, tm, "marked", now.Add(-3*time.Hour))
	require.NoError(t, db.Model(&repository.TicketModel{}).Where("id = ?", marked.ID).Update("sla_breached_at", now).Error)
	for _, status := range []string{domain.StatusResolved, domain.StatusClosed, domain.StatusCancelled} {
		tk := clocked(t, repo, db, tm, status, now.Add(-4*time.Hour))
		require.NoError(t, db.Model(&repository.TicketModel{}).Where("id = ?", tk.ID).Update("status", status).Error)
	}
	inProgress := clocked(t, repo, db, tm, "inProgress", now.Add(-5*time.Hour))
	require.NoError(t, db.Model(&repository.TicketModel{}).Where("id = ?", inProgress.ID).Update("status", domain.StatusInProgress).Error)

	ids, err := repo.ListOverdue(context.Background(), now, 10)
	require.NoError(t, err)
	assert.Equal(t, []string{inProgress.ID, later.ID, late.ID}, ids)

	ids, err = repo.ListOverdue(context.Background(), now, 1)
	require.NoError(t, err)
	assert.Equal(t, []string{inProgress.ID}, ids, "the limit bounds a call")

	boom := failOn(db, "query", "trouble_tickets")
	_, err = repo.ListOverdue(context.Background(), now, 10)
	assert.ErrorIs(t, err, boom)
}

func TestLockOverdue(t *testing.T) {
	db := newDB(t)
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)
	now := t0.Add(10 * time.Hour)
	tk := clocked(t, repo, db, tm, "late", now.Add(-time.Hour))
	fresh := clocked(t, repo, db, tm, "fresh", now.Add(time.Hour))
	lock := func(id string) (domain.Ticket, error) {
		var got domain.Ticket
		err := tm.Run(context.Background(), func(ctx context.Context) error {
			var err error
			got, err = repo.LockOverdue(ctx, id, now)
			return err
		})
		return got, err
	}

	got, err := lock(tk.ID)
	require.NoError(t, err)
	assert.Equal(t, tk, got)
	_, err = lock(fresh.ID)
	assert.ErrorIs(t, err, domain.ErrNotFound, "not overdue")
	_, err = lock("00000000-0000-4000-8000-000000000000")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	// A row another transaction holds is skipped, not waited for.
	holder := make(chan struct{})
	release := make(chan struct{})
	held := make(chan error, 1)
	go func() {
		held <- tm.Run(context.Background(), func(ctx context.Context) error {
			if _, err := repo.FindTicket(ctx, tk.ID, true); err != nil {
				return err
			}
			close(holder)
			<-release
			return nil
		})
	}()
	<-holder
	// Bounded, so that a lock that waits fails the assertion instead of hanging the test.
	locked := make(chan error, 1)
	go func() {
		_, err := lock(tk.ID)
		locked <- err
	}()
	select {
	case err = <-locked:
	case <-time.After(20 * time.Second):
		err = errors.New("LockOverdue is waiting for the held row")
	}
	close(release)
	require.NoError(t, <-held)
	assert.ErrorIs(t, err, domain.ErrNotFound, "locked by another transaction")

	boom := failOn(db, "query", "trouble_tickets")
	_, err = lock(tk.ID)
	assert.ErrorIs(t, err, boom)
}

func TestSaveBreach_Failures(t *testing.T) {
	db := newDB(t)
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)

	assert.ErrorIs(t, repo.SaveBreach(context.Background(), domain.Ticket{}), repository.ErrNoTransaction)
	err := tm.Run(context.Background(), func(ctx context.Context) error {
		return repo.SaveBreach(ctx, domain.NewTicket(manual("ghost"), t0))
	})
	assert.ErrorIs(t, err, domain.ErrNotFound)
	boom := failOn(db, "update", "trouble_tickets")
	err = tm.Run(context.Background(), func(ctx context.Context) error {
		return repo.SaveBreach(ctx, domain.NewTicket(manual("ghost"), t0))
	})
	assert.ErrorIs(t, err, boom)
}
