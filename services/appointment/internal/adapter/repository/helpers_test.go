package repository_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/appointment/internal/adapter/repository"
	"tmf/services/appointment/internal/core/domain"
)

// run executes fn under TransactionManager.Run, the only way a write reaches the repository.
func run(t *testing.T, db *gorm.DB, fn func(ctx context.Context) error) error {
	t.Helper()
	return repository.NewTransactionManager(db).Run(context.Background(), fn)
}

// stepsBackTo is the number of down steps from the latest migration to the schema at version v, so a
// test that rolls back to a version does not name a count that the next migration would change.
func stepsBackTo(t *testing.T, v int) int {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("migrations", "*.up.sql"))
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(files), v, "the schema to roll back to exists")
	return v - len(files)
}

var slot = time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)

// booking returns an appointment of tech in the slot starting at start, and its work order.
func booking(id, tech string, start time.Time) (*domain.Appointment, *domain.WorkOrder) {
	created := time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	a := &domain.Appointment{
		ID: id, TechnicianID: tech, Start: start, End: start.Add(2 * time.Hour), Status: domain.AppointmentConfirmed,
		CustomerID: "cust-1", OrderID: "ord-" + id, PlaceID: "place-1", CreatedAt: created, UpdatedAt: created,
	}
	w := &domain.WorkOrder{
		ID: "00000000-0000-0000-0000-0000000000" + id[len(id)-2:], AppointmentID: id, TechnicianID: tech,
		WorkType: domain.WorkTypeInstallation, State: domain.WorkAcknowledged, ScheduledStart: a.Start, ScheduledEnd: a.End,
		OrderID: a.OrderID, CreatedAt: created, UpdatedAt: created,
	}
	return a, w
}

func uid(n string) string { return "11111111-1111-1111-1111-1111111111" + n }

func mustBook(t *testing.T, db *gorm.DB, repo *repository.Repo, id, tech string, start time.Time) (*domain.Appointment, *domain.WorkOrder) {
	t.Helper()
	a, w := booking(uid(id), tech, start)
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.CreateAppointment(ctx, a, w) }))
	return a, w
}

// failOn makes every statement of the kind on the table fail with the returned error.
func failOn(db *gorm.DB, kind, table string) error {
	boom := errors.New("injected " + kind + " failure on " + table)
	fail := func(tx *gorm.DB) {
		if tx.Statement.Table == table {
			_ = tx.AddError(boom)
		}
	}
	name := "fail:" + kind + ":" + table
	switch kind {
	case "query", "count":
		_ = db.Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
			if _, isCount := tx.Statement.Dest.(*int64); isCount == (kind == "count") {
				fail(tx)
			}
		})
	case "create":
		_ = db.Callback().Create().Before("gorm:create").Register(name, fail)
	case "delete":
		_ = db.Callback().Delete().Before("gorm:delete").Register(name, fail)
	case "update":
		_ = db.Callback().Update().Before("gorm:update").Register(name, fail)
	}
	return boom
}
