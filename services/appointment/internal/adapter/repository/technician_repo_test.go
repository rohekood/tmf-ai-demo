package repository_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/appointment/internal/adapter/repository"
	"tmf/services/appointment/internal/core/domain"
)

func TestTechnicians_CreateGetAndReplaceAvailability(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	ann := &domain.Technician{
		ID: "TECH-9", Name: "Ann", Areas: []string{"3511ab", "utrecht"},
		Shifts: []domain.Shift{{Weekday: time.Sunday, Start: 0, End: 1440}, {Weekday: time.Monday, Start: 480, End: 720}, {Weekday: time.Monday, Start: 780, End: 960}},
	}
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.CreateTechnician(ctx, ann) }))

	got, err := repo.GetTechnician(ctx, "TECH-9")
	require.NoError(t, err)
	assert.Equal(t, ann, got, "Sunday is weekday 0 and round-trips, as do two windows of one day")

	err = run(t, db, func(ctx context.Context) error {
		return repo.CreateTechnician(ctx, &domain.Technician{ID: "TECH-9", Name: "again"})
	})
	assert.ErrorIs(t, err, domain.ErrAlreadyExists)

	ann.Name, ann.Areas, ann.Shifts = "Ann B", []string{"delft"}, nil
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.UpdateTechnician(ctx, ann) }))
	got, err = repo.GetTechnician(ctx, "TECH-9")
	require.NoError(t, err)
	assert.Equal(t, &domain.Technician{ID: "TECH-9", Name: "Ann B", Areas: []string{"delft"}, Shifts: []domain.Shift{}}, got)

	err = run(t, db, func(ctx context.Context) error {
		return repo.UpdateTechnician(ctx, &domain.Technician{ID: "nobody", Name: "x"})
	})
	assert.ErrorIs(t, err, domain.ErrNotFound)

	// A technician with no shifts and no areas is valid: never offered, but known.
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		return repo.CreateTechnician(ctx, &domain.Technician{ID: "TECH-8", Name: "Idle"})
	}))

	// Another technician is untouched, and the list carries each one's own windows.
	all, err := repo.ListTechnicians(ctx)
	require.NoError(t, err)
	require.Len(t, all, 4)
	assert.Equal(t, domain.WorkWeek(8, 16), all[0].Shifts)
	assert.Equal(t, "TECH-8", all[2].ID)
	assert.Equal(t, "TECH-9", all[3].ID)
	assert.Empty(t, all[3].Shifts)

	// A write outside TransactionManager.Run is refused.
	assert.ErrorIs(t, repo.CreateTechnician(ctx, ann), repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.UpdateTechnician(ctx, ann), repository.ErrNoTransaction)
}

func TestTechnicians_ConcurrentReplacementsSerialiseOnTheTechnicianRow(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = run(t, db, func(ctx context.Context) error {
				return repo.UpdateTechnician(ctx, &domain.Technician{
					ID: "TECH-001", Name: "n", Shifts: domain.WorkWeek(8, 16), Areas: []string{"a", "b"},
				})
			})
		}()
	}
	allDone := make(chan struct{})
	go func() { wg.Wait(); close(allDone) }()
	select {
	case <-allDone:
	case <-time.After(30 * time.Second):
		t.Fatal("timed out waiting for the concurrent replacements: deadlock")
	}
	for _, err := range errs {
		assert.NoError(t, err, "no collision on the primary keys of the rows being replaced")
	}
	got, err := repo.GetTechnician(context.Background(), "TECH-001")
	require.NoError(t, err)
	assert.Len(t, got.Shifts, 5)
	assert.Equal(t, []string{"a", "b"}, got.Areas)
}

func TestAppointment_StoresThePlaceItWasBookedFor(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	a, w := booking(uid("01"), "TECH-001", slot)
	a.Place = domain.Place{City: "Utrecht", Postcode: "3511 AB"}
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.CreateAppointment(ctx, a, w) }))
	got, err := repo.GetAppointment(context.Background(), a.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.Place{City: "Utrecht", Postcode: "3511 AB"}, got.Place)
}

func TestLockTechnicianShared_ReadsUnderAShareLockThatBlocksAReplacement(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()

	_, err := repo.LockTechnicianShared(ctx, "TECH-001")
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	err = run(t, db, func(ctx context.Context) error {
		_, err := repo.LockTechnicianShared(ctx, "nobody")
		return err
	})
	assert.ErrorIs(t, err, domain.ErrNotFound)

	const wait = 20 * time.Second
	locked, release := make(chan struct{}), make(chan struct{})
	held := make(chan error, 1)
	var releaseOnce sync.Once
	releaseHeld := func() { releaseOnce.Do(func() { close(release) }) }
	go func() {
		held <- run(t, db, func(ctx context.Context) error {
			got, err := repo.LockTechnicianShared(ctx, "TECH-001")
			if err != nil {
				return err
			}
			assert.Equal(t, domain.WorkWeek(8, 16), got.Shifts)
			assert.Equal(t, []string{domain.AnyArea}, got.Areas)
			close(locked)
			<-release
			return nil
		})
	}()
	select {
	case <-locked:
	case err := <-held:
		t.Fatalf("the share lock was never taken: %v", err)
	case <-time.After(wait):
		t.Fatalf("timed out waiting for the share lock to be taken")
	}
	replaced := make(chan error, 1)
	go func() {
		replaced <- run(t, db, func(ctx context.Context) error {
			return repo.UpdateTechnician(ctx, &domain.Technician{ID: "TECH-001", Name: "n"})
		})
	}()
	select {
	case err := <-replaced:
		releaseHeld()
		select {
		case herr := <-held:
			_ = herr
		case <-time.After(wait):
		}
		t.Fatalf("the replacement finished while the share lock was held: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	// Another share lock is not blocked by the first (bookings do not queue behind each other).
	err = run(t, db, func(ctx context.Context) error {
		_, err := repo.LockTechnicianShared(ctx, "TECH-002")
		return err
	})
	if err != nil {
		releaseHeld()
	}
	require.NoError(t, err)
	releaseHeld()
	select {
	case err := <-held:
		require.NoError(t, err)
	case <-time.After(wait):
		t.Fatalf("timed out waiting for the held transaction to finish")
	}
	select {
	case err := <-replaced:
		require.NoError(t, err)
	case <-time.After(wait):
		t.Fatalf("timed out waiting for the replacement to finish after the lock was released")
	}
}

// UpdateTechnician locks the row FOR UPDATE (deliberately), which conflicts with a key share lock: the lock a
// foreign key check (an appointment insert) takes on the technician. The write of the name alone
// would not (FOR NO KEY UPDATE is compatible with it), so this fails if only the explicit lock goes.
func TestUpdateTechnician_WaitsForAKeyShareHolder(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	const wait = 20 * time.Second
	locked, release := make(chan struct{}), make(chan struct{})
	held := make(chan error, 1)
	var releaseOnce sync.Once
	releaseHeld := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseHeld()
	go func() {
		held <- run(t, db, func(ctx context.Context) error {
			var id string
			if err := repository.GetTx(ctx, db).Raw(`SELECT id FROM technicians WHERE id = 'TECH-001' FOR KEY SHARE`).Scan(&id).Error; err != nil {
				return err
			}
			close(locked)
			<-release
			return nil
		})
	}()
	select {
	case <-locked:
	case err := <-held:
		t.Fatalf("the key share lock was never taken: %v", err)
	case <-time.After(wait):
		t.Fatalf("timed out waiting for the key share lock")
	}
	replaced := make(chan error, 1)
	go func() {
		replaced <- run(t, db, func(ctx context.Context) error {
			return repo.UpdateTechnician(ctx, &domain.Technician{ID: "TECH-001", Name: "n"})
		})
	}()
	deadline := time.After(wait)
	for waiting := false; !waiting; {
		select {
		case err := <-replaced:
			t.Fatalf("the replacement finished while a key share lock was held: %v", err)
		case <-deadline:
			t.Fatalf("the replacement never waited for the lock within %s", wait)
		case <-time.After(10 * time.Millisecond):
			// Only the replacement's own locking read of the technician counts as the waiter.
			var n int
			require.NoError(t, db.Raw(`SELECT count(*) FROM pg_stat_activity
				WHERE datname = current_database() AND wait_event_type = 'Lock'
				AND query LIKE '%"technicians"%' AND query LIKE '%FOR UPDATE%'`).Scan(&n).Error)
			waiting = n > 0
		}
	}
	releaseHeld()
	require.NoError(t, <-held)
	select {
	case err := <-replaced:
		require.NoError(t, err)
	case <-time.After(wait):
		t.Fatal("the replacement did not finish after the lock was released")
	}
}
