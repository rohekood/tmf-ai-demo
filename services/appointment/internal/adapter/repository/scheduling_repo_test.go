package repository_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/appointment/internal/adapter/repository"
	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
)

func TestMigrate_SeedsNoTechnicianAndIsIdempotent(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Migrate(url), "a second run has nothing to apply")

	techs, err := repository.NewRepo(openDB(t, url)).ListTechnicians(context.Background())
	require.NoError(t, err)
	assert.Empty(t, techs, "the technicians belong to the workforce system: migrations are schema only")

	assert.ErrorContains(t, repository.Migrate("postgres://nobody@127.0.0.1:1/none?sslmode=disable"), "failed to initialize migrations")
	restore := repository.SetNewSource(func() (source.Driver, error) { return nil, errors.New("no files") })
	defer restore()
	assert.ErrorContains(t, repository.Migrate(url), "failed to read the embedded migrations")
}

// A database that ran the migrations of the time has the crew they seeded: it is kept, and a
// database upgraded from before the availability migration gets its shifts and areas, as before.
func TestMigrate_AnExistingCrewIsKeptAndGivenItsAvailability(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Steps(url, stepsBackTo(t, 4)))
	db := openDB(t, url)
	require.NoError(t, db.Exec(`INSERT INTO technicians (id, name) VALUES ('TECH-001', 'Field technician 1'), ('TECH-002', 'Field technician 2')`).Error)

	require.NoError(t, repository.Migrate(url))
	techs, err := repository.NewRepo(db).ListTechnicians(context.Background())
	require.NoError(t, err)
	crew := func(id, name string) domain.Technician {
		return domain.Technician{ID: id, Name: name, Shifts: domain.WorkWeek(8, 16), Areas: []string{domain.AnyArea}}
	}
	assert.Equal(t, []domain.Technician{crew("TECH-001", "Field technician 1"), crew("TECH-002", "Field technician 2")}, techs)
}

func TestMigrate_ReportsAConflictingSchema(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, openDB(t, url).Exec("CREATE TABLE technicians (id int)").Error)
	assert.ErrorContains(t, repository.Migrate(url), "failed to run migrations")
}

func TestMigrations_DownAndUpAgain(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Steps(url, stepsBackTo(t, 0)))
	var n int64
	require.NoError(t, openDB(t, url).Raw(`SELECT count(*) FROM information_schema.tables WHERE table_name IN ('technicians', 'technician_shifts', 'technician_areas', 'appointments', 'work_orders', 'outbox_events')`).Scan(&n).Error)
	assert.Zero(t, n)
	require.NoError(t, repository.Migrate(url))
}

func TestGetTechnician(t *testing.T) {
	repo := repository.NewRepo(newDB(t))
	got, err := repo.GetTechnician(context.Background(), "TECH-002")
	require.NoError(t, err)
	assert.Equal(t, "TECH-002", got.ID)
	_, err = repo.GetTechnician(context.Background(), "nobody")
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestCreateAppointment_RoundTripsAndRefusesTheSameTechnicianAndSlot(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()

	a, w := mustBook(t, db, repo, "01", "TECH-001", slot)
	assert.Equal(t, w.ID, a.WorkOrderID)

	got, err := repo.GetAppointment(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, a, got)
	gotW, err := repo.GetWorkOrder(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, w, gotW)

	dup, dupW := booking(uid("02"), "TECH-001", slot)
	err = run(t, db, func(ctx context.Context) error { return repo.CreateAppointment(ctx, dup, dupW) })
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable)

	other, otherW := booking(uid("03"), "TECH-002", slot)
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.CreateAppointment(ctx, other, otherW) }),
		"another technician is free in the same slot")
	next, nextW := booking(uid("04"), "TECH-001", slot.Add(2*time.Hour))
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.CreateAppointment(ctx, next, nextW) }),
		"the same technician in the next slot")

	var n int64
	require.NoError(t, db.Table("appointments").Count(&n).Error)
	assert.EqualValues(t, 3, n, "the refused booking left nothing behind")
}

func TestCreateAppointment_ForeignAndCheckViolationsAreReportedAsIs(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	a, w := booking(uid("05"), "nobody", slot)
	err := run(t, db, func(ctx context.Context) error { return repo.CreateAppointment(ctx, a, w) })
	require.Error(t, err)
	assert.NotErrorIs(t, err, domain.ErrSlotUnavailable)
}

// Many requests for the same technician and slot at once: the unique constraint lets exactly one
// through, however they interleave.
func TestCreateAppointment_ConcurrentBookingsOfOneSlotAdmitExactlyOne(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	const racers = 12
	var wins, refused atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, w := booking(uid("01"), "TECH-001", slot)
			a.ID = "22222222-2222-2222-2222-2222222222" + twoDigits(i)
			w.ID = "33333333-3333-3333-3333-3333333333" + twoDigits(i)
			w.AppointmentID = a.ID
			<-start
			err := run(t, db, func(ctx context.Context) error { return repo.CreateAppointment(ctx, a, w) })
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, domain.ErrSlotUnavailable):
				refused.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	assert.EqualValues(t, 1, wins.Load(), "exactly one booking wins")
	assert.EqualValues(t, racers-1, refused.Load())
	var n int64
	require.NoError(t, db.Table("appointments").Count(&n).Error)
	assert.EqualValues(t, 1, n)
	require.NoError(t, db.Table("work_orders").Count(&n).Error)
	assert.EqualValues(t, 1, n, "the losers' work orders rolled back with their appointments")
}

func twoDigits(i int) string { return string(rune('0'+i/10)) + string(rune('0'+i%10)) }

func TestBookedSlots(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	mustBook(t, db, repo, "01", "TECH-001", slot)
	mustBook(t, db, repo, "02", "TECH-002", slot)
	mustBook(t, db, repo, "03", "TECH-001", slot.Add(2*time.Hour))

	got, err := repo.BookedSlots(context.Background(), slot, slot.Add(2*time.Hour))
	require.NoError(t, err)
	assert.ElementsMatch(t, []domain.BookedSlot{{Start: slot, TechnicianID: "TECH-001"}, {Start: slot, TechnicianID: "TECH-002"}}, got,
		"the range is [from, to): the later slot is outside")
}

func TestListAppointments_FiltersPagesAndCounts(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	mustBook(t, db, repo, "01", "TECH-001", slot)
	mustBook(t, db, repo, "02", "TECH-001", slot.Add(2*time.Hour))
	mustBook(t, db, repo, "03", "TECH-001", slot.Add(4*time.Hour))
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		return repo.SetAppointmentStatus(ctx, uid("01"), domain.AppointmentCompleted, time.Now())
	}))

	all, total, err := repo.ListAppointments(ctx, ports.AppointmentFilter{Limit: 2})
	require.NoError(t, err)
	assert.Equal(t, 3, total)
	require.Len(t, all, 2)
	assert.Equal(t, uid("03"), all[0].ID, "latest slot first")
	assert.NotEmpty(t, all[0].WorkOrderID)

	page2, _, err := repo.ListAppointments(ctx, ports.AppointmentFilter{Offset: 2, Limit: 2})
	require.NoError(t, err)
	require.Len(t, page2, 1)
	assert.Equal(t, uid("01"), page2[0].ID)

	byOrder, total, err := repo.ListAppointments(ctx, ports.AppointmentFilter{OrderID: "ord-" + uid("02"), Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	assert.Equal(t, uid("02"), byOrder[0].ID)

	done, total, err := repo.ListAppointments(ctx, ports.AppointmentFilter{Status: domain.AppointmentCompleted, Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	assert.Equal(t, uid("01"), done[0].ID)
}

func TestListAppointments_FiltersByCustomer(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	mustBook(t, db, repo, "01", "TECH-001", slot)
	other, w := booking(uid("02"), "TECH-001", slot.Add(2*time.Hour))
	other.CustomerID = "cust-2"
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.CreateAppointment(ctx, other, w) }))

	mine, total, err := repo.ListAppointments(context.Background(), ports.AppointmentFilter{CustomerID: "cust-2", Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	require.Len(t, mine, 1)
	assert.Equal(t, uid("02"), mine[0].ID)

	none, total, err := repo.ListAppointments(context.Background(), ports.AppointmentFilter{CustomerID: "cust-3", Limit: 10})
	require.NoError(t, err)
	assert.Zero(t, total)
	assert.Empty(t, none)
}

func TestGetAppointment_NotFound(t *testing.T) {
	_, err := repository.NewRepo(newDB(t)).GetAppointment(context.Background(), uid("99"))
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestWorkOrders_UpdateListLock(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	_, w1 := mustBook(t, db, repo, "01", "TECH-001", slot)
	_, w2 := mustBook(t, db, repo, "02", "TECH-001", slot.Add(2*time.Hour))

	done := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		locked, err := repo.LockWorkOrder(ctx, w1.ID)
		require.NoError(t, err)
		started, _, err := locked.Transition(domain.WorkInProgress, done)
		require.NoError(t, err)
		upd, _, err := started.Transition(domain.WorkCompleted, done)
		require.NoError(t, err)
		return repo.UpdateWorkOrder(ctx, &upd)
	}))
	got, err := repo.GetWorkOrder(ctx, w1.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.WorkCompleted, got.State)
	require.NotNil(t, got.CompletedAt)
	assert.Equal(t, done, *got.CompletedAt)

	all, total, err := repo.ListWorkOrders(ctx, ports.WorkOrderFilter{Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	assert.Len(t, all, 2)
	byState, total, err := repo.ListWorkOrders(ctx, ports.WorkOrderFilter{State: domain.WorkAcknowledged, Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	assert.Equal(t, w2.ID, byState[0].ID)
	byApp, _, err := repo.ListWorkOrders(ctx, ports.WorkOrderFilter{AppointmentID: uid("01"), OrderID: w1.OrderID, Limit: 10})
	require.NoError(t, err)
	require.Len(t, byApp, 1)
	assert.Equal(t, w1.ID, byApp[0].ID)
	page, _, err := repo.ListWorkOrders(ctx, ports.WorkOrderFilter{Offset: 1, Limit: 10})
	require.NoError(t, err)
	assert.Len(t, page, 1)
}

func TestWorkOrders_NotFound(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	_, err := repo.GetWorkOrder(ctx, uid("99"))
	assert.ErrorIs(t, err, domain.ErrNotFound)

	err = run(t, db, func(ctx context.Context) error { _, err := repo.LockWorkOrder(ctx, uid("99")); return err })
	assert.ErrorIs(t, err, domain.ErrNotFound)
	err = run(t, db, func(ctx context.Context) error { _, err := repo.LockWorkOrderByAppointment(ctx, uid("99")); return err })
	assert.ErrorIs(t, err, domain.ErrNotFound)
	err = run(t, db, func(ctx context.Context) error { return repo.UpdateWorkOrder(ctx, &domain.WorkOrder{ID: uid("99")}) })
	assert.ErrorIs(t, err, domain.ErrNotFound)
	err = run(t, db, func(ctx context.Context) error {
		return repo.MoveAppointment(ctx, uid("99"), "TECH-001", slot, slot.Add(2*time.Hour), time.Now())
	})
	assert.ErrorIs(t, err, domain.ErrNotFound)
	err = run(t, db, func(ctx context.Context) error {
		return repo.SetAppointmentStatus(ctx, uid("99"), domain.AppointmentCompleted, time.Now())
	})
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestRepositoryReportsStorageFailuresUnchanged(t *testing.T) {
	const apps, works, techs = "appointments", "work_orders", "technicians"
	tests := []struct {
		name, kind, tbl string
		call            func(repo *repository.Repo, ctx context.Context) error
	}{
		{"list technicians", "query", techs, func(r *repository.Repo, ctx context.Context) error { _, err := r.ListTechnicians(ctx); return err }},
		{"get technician", "query", techs, func(r *repository.Repo, ctx context.Context) error {
			_, err := r.GetTechnician(ctx, "TECH-001")
			return err
		}},
		{"list technician shifts", "query", "technician_shifts", func(r *repository.Repo, ctx context.Context) error {
			_, err := r.ListTechnicians(ctx)
			return err
		}},
		{"list technician areas", "query", "technician_areas", func(r *repository.Repo, ctx context.Context) error {
			_, err := r.ListTechnicians(ctx)
			return err
		}},
		{"create technician", "create", techs, func(r *repository.Repo, ctx context.Context) error {
			return r.CreateTechnician(ctx, &domain.Technician{ID: "T9", Name: "n"})
		}},
		{"create technician shifts", "create", "technician_shifts", func(r *repository.Repo, ctx context.Context) error {
			return r.CreateTechnician(ctx, &domain.Technician{ID: "T9", Name: "n", Shifts: domain.WorkWeek(8, 16)})
		}},
		{"create technician areas", "create", "technician_areas", func(r *repository.Repo, ctx context.Context) error {
			return r.CreateTechnician(ctx, &domain.Technician{ID: "T9", Name: "n", Areas: []string{"*"}})
		}},
		{"lock technician", "query", techs, func(r *repository.Repo, ctx context.Context) error {
			return r.UpdateTechnician(ctx, &domain.Technician{ID: "TECH-001", Name: "n"})
		}},
		{"rename technician", "update", techs, func(r *repository.Repo, ctx context.Context) error {
			return r.UpdateTechnician(ctx, &domain.Technician{ID: "TECH-001", Name: "n"})
		}},
		{"delete technician shifts", "delete", "technician_shifts", func(r *repository.Repo, ctx context.Context) error {
			return r.UpdateTechnician(ctx, &domain.Technician{ID: "TECH-001", Name: "n"})
		}},
		{"delete technician areas", "delete", "technician_areas", func(r *repository.Repo, ctx context.Context) error {
			return r.UpdateTechnician(ctx, &domain.Technician{ID: "TECH-001", Name: "n"})
		}},
		{"replace technician shifts", "create", "technician_shifts", func(r *repository.Repo, ctx context.Context) error {
			return r.UpdateTechnician(ctx, &domain.Technician{ID: "TECH-001", Name: "n", Shifts: domain.WorkWeek(8, 16)})
		}},
		{"replace technician areas", "create", "technician_areas", func(r *repository.Repo, ctx context.Context) error {
			return r.UpdateTechnician(ctx, &domain.Technician{ID: "TECH-001", Name: "n", Areas: []string{"x"}})
		}},
		{"booked slots", "query", apps, func(r *repository.Repo, ctx context.Context) error {
			_, err := r.BookedSlots(ctx, slot, slot.Add(time.Hour))
			return err
		}},
		{"create appointment", "create", apps, func(r *repository.Repo, ctx context.Context) error {
			a, w := booking(uid("05"), "TECH-001", slot)
			return r.CreateAppointment(ctx, a, w)
		}},
		{"create work order", "create", works, func(r *repository.Repo, ctx context.Context) error {
			a, w := booking(uid("05"), "TECH-001", slot)
			return r.CreateAppointment(ctx, a, w)
		}},
		{"get appointment", "query", apps, func(r *repository.Repo, ctx context.Context) error {
			_, err := r.GetAppointment(ctx, uid("05"))
			return err
		}},
		{"list appointments count", "count", apps, func(r *repository.Repo, ctx context.Context) error {
			_, _, err := r.ListAppointments(ctx, ports.AppointmentFilter{Limit: 5})
			return err
		}},
		{"list appointments page", "query", apps, func(r *repository.Repo, ctx context.Context) error {
			_, _, err := r.ListAppointments(ctx, ports.AppointmentFilter{Limit: 5})
			return err
		}},
		{"get work order", "query", works, func(r *repository.Repo, ctx context.Context) error {
			_, err := r.GetWorkOrder(ctx, uid("05"))
			return err
		}},
		{"lock work order", "query", works, func(r *repository.Repo, ctx context.Context) error {
			_, err := r.LockWorkOrder(ctx, uid("05"))
			return err
		}},
		{"list work orders count", "count", works, func(r *repository.Repo, ctx context.Context) error {
			_, _, err := r.ListWorkOrders(ctx, ports.WorkOrderFilter{Limit: 5})
			return err
		}},
		{"list work orders page", "query", works, func(r *repository.Repo, ctx context.Context) error {
			_, _, err := r.ListWorkOrders(ctx, ports.WorkOrderFilter{Limit: 5})
			return err
		}},
		{"lock work order by appointment", "query", works, func(r *repository.Repo, ctx context.Context) error {
			_, err := r.LockWorkOrderByAppointment(ctx, uid("05"))
			return err
		}},
		{"move appointment", "update", apps, func(r *repository.Repo, ctx context.Context) error {
			return r.MoveAppointment(ctx, uid("05"), "TECH-001", slot, slot.Add(2*time.Hour), time.Now())
		}},
		{"update work order", "update", works, func(r *repository.Repo, ctx context.Context) error {
			return r.UpdateWorkOrder(ctx, &domain.WorkOrder{ID: uid("05")})
		}},
		{"set appointment status", "update", apps, func(r *repository.Repo, ctx context.Context) error {
			return r.SetAppointmentStatus(ctx, uid("05"), domain.AppointmentCompleted, time.Now())
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db := newDB(t)
			boom := failOn(db, tc.kind, tc.tbl)
			repo := repository.NewRepo(db)

			err := run(t, db, func(ctx context.Context) error { return tc.call(repo, ctx) })

			assert.ErrorIs(t, err, boom)
		})
	}
}

func TestWritesOutsideRunFailAndWriteNothing(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	a, w := booking(uid("05"), "TECH-001", slot)

	assert.ErrorIs(t, repo.CreateAppointment(ctx, a, w), repository.ErrNoTransaction)
	_, err := repo.LockWorkOrder(ctx, w.ID)
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.UpdateWorkOrder(ctx, w), repository.ErrNoTransaction)
	_, err = repo.LockWorkOrderByAppointment(ctx, a.ID)
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.MoveAppointment(ctx, a.ID, "TECH-001", slot, slot, time.Now()), repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.SetAppointmentStatus(ctx, a.ID, domain.AppointmentCompleted, time.Now()), repository.ErrNoTransaction)

	var n int64
	require.NoError(t, db.Table("appointments").Count(&n).Error)
	assert.Zero(t, n)
}

// cancel marks the appointment and its work order cancelled, as the use case does.
func cancel(t *testing.T, db *gorm.DB, repo *repository.Repo, a *domain.Appointment) {
	t.Helper()
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		w, err := repo.LockWorkOrderByAppointment(ctx, a.ID)
		require.NoError(t, err)
		cw, _, err := w.Cancel(slot)
		require.NoError(t, err)
		if err := repo.UpdateWorkOrder(ctx, &cw); err != nil {
			return err
		}
		return repo.SetAppointmentStatus(ctx, a.ID, domain.AppointmentCancelled, slot)
	}))
}

// The cancel model: a cancelled appointment stays as history but no longer holds its slot, because
// the unique index only covers the appointments that are not cancelled.
func TestCancelledAppointmentFreesItsSlotAndStaysAsHistory(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	a, _ := mustBook(t, db, repo, "01", "TECH-001", slot)

	dup, dupW := booking(uid("02"), "TECH-001", slot)
	err := run(t, db, func(ctx context.Context) error { return repo.CreateAppointment(ctx, dup, dupW) })
	require.ErrorIs(t, err, domain.ErrSlotUnavailable, "held while live")

	cancel(t, db, repo, a)
	booked, err := repo.BookedSlots(ctx, slot, slot.Add(time.Hour))
	require.NoError(t, err)
	assert.Empty(t, booked, "a cancelled appointment is not a booked slot")

	dup, dupW = booking(uid("02"), "TECH-001", slot)
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.CreateAppointment(ctx, dup, dupW) }),
		"the slot is bookable again")

	got, err := repo.GetAppointment(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.AppointmentCancelled, got.Status, "the cancelled one is still there")
	gotW, err := repo.GetWorkOrder(ctx, got.WorkOrderID)
	require.NoError(t, err)
	assert.Equal(t, domain.WorkCancelled, gotW.State)

	// Two cancelled appointments of one slot may coexist.
	again, againW := booking(uid("03"), "TECH-001", slot)
	cancel(t, db, repo, dup)
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.CreateAppointment(ctx, again, againW) }))
	cancel(t, db, repo, again)
	var n int64
	require.NoError(t, db.Table("appointments").Where("status = ?", domain.AppointmentCancelled).Count(&n).Error)
	assert.EqualValues(t, 3, n)
}

func TestMoveAppointment_MovesTheSlotAndTheTechnicianAndTheUniqueIndexRefusesATakenOne(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	a, w := mustBook(t, db, repo, "01", "TECH-001", slot)
	mustBook(t, db, repo, "02", "TECH-001", slot.Add(2*time.Hour))

	next := slot.Add(24 * time.Hour)
	at := slot.Add(time.Minute)
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		locked, err := repo.LockWorkOrderByAppointment(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, w.ID, locked.ID)
		moved, err := locked.Reschedule("TECH-002", next, next.Add(2*time.Hour), at)
		require.NoError(t, err)
		if err := repo.MoveAppointment(ctx, a.ID, "TECH-002", next, next.Add(2*time.Hour), at); err != nil {
			return err
		}
		return repo.UpdateWorkOrder(ctx, &moved)
	}))
	got, err := repo.GetAppointment(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, "TECH-002", got.TechnicianID)
	assert.Equal(t, next, got.Start)
	assert.Equal(t, next.Add(2*time.Hour), got.End)
	assert.Equal(t, at, got.UpdatedAt)
	gotW, err := repo.GetWorkOrder(ctx, w.ID)
	require.NoError(t, err)
	assert.Equal(t, "TECH-002", gotW.TechnicianID)
	assert.Equal(t, next, gotW.ScheduledStart)
	assert.Equal(t, domain.WorkAcknowledged, gotW.State)

	err = run(t, db, func(ctx context.Context) error {
		return repo.MoveAppointment(ctx, a.ID, "TECH-001", slot.Add(2*time.Hour), slot.Add(4*time.Hour), at)
	})
	assert.ErrorIs(t, err, domain.ErrSlotUnavailable, "TECH-001 is booked in that slot")
}

// A reschedule and a booking racing for one free slot of one technician: the unique index lets
// exactly one through.
func TestMoveAppointment_RacingABookingForTheSameSlotAdmitsExactlyOne(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	a, _ := mustBook(t, db, repo, "01", "TECH-001", slot.Add(2*time.Hour))
	target := slot

	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		errs[0] = run(t, db, func(ctx context.Context) error {
			return repo.MoveAppointment(ctx, a.ID, "TECH-001", target, target.Add(2*time.Hour), target)
		})
	}()
	go func() {
		defer wg.Done()
		<-start
		b, bw := booking(uid("02"), "TECH-001", target)
		errs[1] = run(t, db, func(ctx context.Context) error { return repo.CreateAppointment(ctx, b, bw) })
	}()
	close(start)
	wg.Wait()

	wins := 0
	for _, err := range errs {
		if err == nil {
			wins++
		} else {
			assert.ErrorIs(t, err, domain.ErrSlotUnavailable)
		}
	}
	assert.Equal(t, 1, wins)
	var n int64
	require.NoError(t, db.Table("appointments").Where("technician_id = ? AND slot_start = ?", "TECH-001", target).Count(&n).Error)
	assert.EqualValues(t, 1, n)
}

// bookForOrder books an appointment of order for tech in start (the work order too) and returns it.
func bookForOrder(t *testing.T, db *gorm.DB, repo *repository.Repo, id, order, tech string, start time.Time) (*domain.Appointment, error) {
	t.Helper()
	a, w := booking(uid(id), tech, start)
	a.OrderID, w.OrderID = order, order
	return a, run(t, db, func(ctx context.Context) error { return repo.CreateAppointment(ctx, a, w) })
}

// A product order holds one live appointment: a second one, in another slot and on another
// technician, is refused as domain.ErrOrderAlreadyBooked (not as a lost slot), the refused booking
// leaves nothing behind, a cancelled appointment frees the order, and an appointment without an
// order is not limited.
func TestCreateAppointment_AnOrderHoldsOneLiveAppointment(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)

	first, err := bookForOrder(t, db, repo, "01", "order-1", "TECH-001", slot)
	require.NoError(t, err)
	_, err = bookForOrder(t, db, repo, "02", "order-1", "TECH-002", slot.Add(2*time.Hour))
	assert.ErrorIs(t, err, domain.ErrOrderAlreadyBooked)
	assert.NotErrorIs(t, err, domain.ErrSlotUnavailable)
	_, err = bookForOrder(t, db, repo, "03", "order-1", "TECH-001", slot)
	require.Error(t, err, "slot and order both clash: refused, whichever index reports it first")
	assert.True(t, errors.Is(err, domain.ErrOrderAlreadyBooked) || errors.Is(err, domain.ErrSlotUnavailable))

	var n int64
	require.NoError(t, db.Table("work_orders").Count(&n).Error)
	assert.EqualValues(t, 1, n, "the refused bookings left nothing behind")

	_, err = bookForOrder(t, db, repo, "04", "order-2", "TECH-002", slot)
	require.NoError(t, err, "another order books freely")
	_, err = bookForOrder(t, db, repo, "05", "", "TECH-001", slot.Add(2*time.Hour))
	require.NoError(t, err)
	_, err = bookForOrder(t, db, repo, "06", "", "TECH-002", slot.Add(2*time.Hour))
	require.NoError(t, err, "appointments without an order are not limited")

	cancel(t, db, repo, first)
	_, err = bookForOrder(t, db, repo, "07", "order-1", "TECH-001", slot.Add(4*time.Hour))
	require.NoError(t, err, "a cancelled appointment frees the order to book again")
}

// Simultaneous bookings of one order, each in a slot of its own (so only the order's index can
// decide): exactly one succeeds against real Postgres, the others get domain.ErrOrderAlreadyBooked.
func TestCreateAppointment_ConcurrentBookingsOfOneOrderAdmitExactlyOne(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	const racers = 8
	var wins, refused atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, w := booking("22222222-2222-2222-2222-2222222222"+twoDigits(i), "TECH-001", slot.Add(time.Duration(i)*2*time.Hour))
			a.OrderID, w.OrderID = "order-race", "order-race"
			w.ID = "33333333-3333-3333-3333-3333333333" + twoDigits(i)
			<-start
			err := run(t, db, func(ctx context.Context) error { return repo.CreateAppointment(ctx, a, w) })
			switch {
			case err == nil:
				wins.Add(1)
			case errors.Is(err, domain.ErrOrderAlreadyBooked):
				refused.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()

	assert.EqualValues(t, 1, wins.Load(), "exactly one booking of the order wins")
	assert.EqualValues(t, racers-1, refused.Load())
	var n int64
	require.NoError(t, db.Table("appointments").Where("order_id = ?", "order-race").Count(&n).Error)
	assert.EqualValues(t, 1, n)
	require.NoError(t, db.Table("work_orders").Where("order_id = ?", "order-race").Count(&n).Error)
	assert.EqualValues(t, 1, n, "the losers' work orders rolled back with their appointments")
}
