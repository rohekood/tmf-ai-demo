package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"tmf/services/pocv/internal/adapter/repository"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestPruneOutbox_RemovesOnlyPublishedRowsOlderThanTheCutoff(t *testing.T) {
	db := setupTestDB(t)
	if err := db.Exec("DELETE FROM outbox_events").Error; err != nil {
		t.Fatal(err)
	}
	ancient := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	add := func(status string, at time.Time) uuid.UUID {
		e := repository.OutboxEventModel{ID: uuid.New(), Topic: "t", Payload: []byte(`{}`), Status: status, CreatedAt: at}
		if err := db.Create(&e).Error; err != nil {
			t.Fatal(err)
		}
		return e.ID
	}
	oldPublished := add(repository.StatusPublished, ancient)
	keep := []uuid.UUID{
		add(repository.StatusPending, ancient),
		add(repository.StatusFailed, ancient),
		add(repository.StatusDead, ancient),
		add(repository.StatusSkippedStale, ancient),
		add(repository.StatusPublished, time.Now()),
	}
	w := NewOutboxWorker(db, &mockPublisher{}, "ex")

	removed, err := w.PruneOutbox(context.Background(), time.Now().Add(-time.Hour))

	if err != nil || removed != 1 {
		t.Fatalf("PruneOutbox = %d, %v; want 1, nil", removed, err)
	}
	var left []uuid.UUID
	if err := db.Model(&repository.OutboxEventModel{}).Pluck("id", &left).Error; err != nil {
		t.Fatal(err)
	}
	if len(left) != len(keep) {
		t.Fatalf("left %v, want exactly %v", left, keep)
	}
	for _, id := range left {
		if id == oldPublished {
			t.Fatal("the old published row survived")
		}
	}
}

func TestPruneOutbox_ReportsAFailure(t *testing.T) {
	db := setupTestDB(t)
	boom := errors.New("boom")
	if err := db.Callback().Delete().Before("gorm:delete").Register("fail-delete", func(tx *gorm.DB) { _ = tx.AddError(boom) }); err != nil {
		t.Fatal(err)
	}
	w := NewOutboxWorker(db, &mockPublisher{}, "ex")

	removed, err := w.PruneOutbox(context.Background(), time.Now())

	if !errors.Is(err, boom) || removed != 0 {
		t.Fatalf("PruneOutbox = %d, %v; want 0, boom", removed, err)
	}
}

// The delete is a write, so like the relay's it refuses a context without a transaction
// (PruneOutbox always reaches it through RunAs).
func TestPruneOn_RefusesAContextWithoutATransaction(t *testing.T) {
	w := NewOutboxWorker(setupTestDB(t), &mockPublisher{}, "ex")

	removed, err := w.pruneOn(context.Background(), time.Now())

	if !errors.Is(err, repository.ErrNoTransaction) || removed != 0 {
		t.Fatalf("pruneOn = %d, %v; want 0, ErrNoTransaction", removed, err)
	}
}
