package repository

import (
	"context"
	"errors"
	"testing"

	"tmf/services/pocv/internal/core/domain"
	"tmf/services/pocv/internal/usecase"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func countRows(t *testing.T, db *gorm.DB, table string) int64 {
	t.Helper()
	var n int64
	must(t, db.Table(table).Count(&n).Error)
	return n
}

// GAP-017: the use case owns the transaction. Two repository calls composed in one Run commit
// together or not at all.
func TestTransactionManager_ComposedRepositoryCallsAreAtomic(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	repo, tm := NewSagaRepository(db), NewTransactionManager(db)
	ctx := context.Background()
	boom := errors.New("boom")
	aliasRB, aliasOK := uuid.New().String(), uuid.New().String()

	rolledBack := auditedSaga()
	err := tm.Run(ctx, func(ctx context.Context) error {
		if err := repo.Create(ctx, rolledBack, nil); err != nil {
			return err
		}
		if err := repo.CreateAlias(ctx, aliasRB, rolledBack.ID); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Run = %v, want boom", err)
	}
	if got, err := repo.Get(ctx, rolledBack.ID); err != nil || got != nil {
		t.Errorf("saga after a failed Run = %v, %v, want nothing written", got, err)
	}
	if got, err := repo.GetByAlias(ctx, aliasRB); err != nil || got != nil {
		t.Errorf("alias after a failed Run = %v, %v, want nothing written", got, err)
	}

	committed := auditedSaga()
	must(t, tm.Run(ctx, func(ctx context.Context) error {
		if err := repo.Create(ctx, committed, nil); err != nil {
			return err
		}
		return repo.CreateAlias(ctx, aliasOK, committed.ID)
	}))
	if got, err := repo.GetByAlias(ctx, aliasOK); err != nil || got == nil || got.ID != committed.ID {
		t.Errorf("alias after a committed Run = %v, %v", got, err)
	}
}

// failAfterUpdate is a repository whose Update writes and then reports a failure, as a second
// repository call of the same unit of work would.
type failAfterUpdate struct {
	*SagaRepository
	err error
}

func (r failAfterUpdate) Update(ctx context.Context, s *domain.SagaInstance, e []domain.OutboxEvent) error {
	if err := r.SagaRepository.Update(ctx, s, e); err != nil {
		return err
	}
	return r.err
}

// A saga step that fails after writing the new state and its outbox events leaves neither: the
// transaction opened by the use case rolls the writes back (before GAP-017 each repository call
// committed on its own, so the half-done step stayed).
func TestSagaUseCase_RollsBackAStepThatFailsAfterWriting(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	repo, tm := NewSagaRepository(db), NewTransactionManager(db)
	ctx := context.Background()
	saga := auditedSaga()
	must(t, create(tm, repo, ctx, saga))
	outboxBefore := countRows(t, db, "outbox_events")

	boom := errors.New("boom")
	uc := usecase.NewSagaUseCase(failAfterUpdate{repo, boom}, tm, nil)
	if err := uc.HandleInventoryReserved(ctx, saga.ID); !errors.Is(err, boom) {
		t.Fatalf("HandleInventoryReserved = %v, want boom", err)
	}
	got, err := repo.Get(ctx, saga.ID)
	must(t, err)
	if got.CurrentStep != saga.CurrentStep || got.Status != saga.Status {
		t.Errorf("saga = %s/%s after the failed step, want it unchanged (%s/%s)", got.CurrentStep, got.Status, saga.CurrentStep, saga.Status)
	}
	if n := countRows(t, db, "outbox_events"); n != outboxBefore {
		t.Errorf("outbox rows = %d after the failed step, want %d", n, outboxBefore)
	}

	must(t, usecase.NewSagaUseCase(repo, tm, nil).HandleInventoryReserved(ctx, saga.ID))
	if n := countRows(t, db, "outbox_events"); n <= outboxBefore {
		t.Errorf("outbox rows = %d after the successful step, want more than %d", n, outboxBefore)
	}
}
