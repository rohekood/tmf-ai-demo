package repository_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-catalog/internal/adapter/publisher"
	"tmf/services/service-catalog/internal/adapter/repository"
	"tmf/services/service-catalog/internal/core/domain"
	"tmf/services/service-catalog/internal/core/ports"
	"tmf/services/service-catalog/internal/usecase"
)

// meetingRepo makes every Update wait (up to window) until two updates have arrived, so two
// patches that run unserialised both finish their cycle check before either writes. With the
// write lock the second patch is still waiting for the lock, never arrives, and the first one
// proceeds when the window ends.
type meetingRepo struct {
	ports.SpecificationRepository
	arrived atomic.Int32
	met     chan struct{}
	once    sync.Once
	window  time.Duration
}

func (m *meetingRepo) Update(ctx context.Context, s *domain.ServiceSpecification) error {
	if m.arrived.Add(1) == 2 {
		m.once.Do(func() { close(m.met) })
	}
	select {
	case <-m.met:
	case <-time.After(m.window):
	}
	return m.SpecificationRepository.Update(ctx, s)
}

func TestLockWrites_RequiresATransaction(t *testing.T) {
	repo := repository.NewSpecificationRepo(newDB(t))
	assert.ErrorIs(t, repo.LockWrites(context.Background()), repository.ErrNoTransaction)
}

func TestConcurrentPatches_EachAddingHalfACycleAdmitExactlyOne(t *testing.T) {
	db := newDB(t)
	base := repository.NewSpecificationRepo(db)
	mustCreate(t, db, base, spec("a", "A", domain.TypeCFS), spec("b", "B", domain.TypeCFS))
	repo := &meetingRepo{SpecificationRepository: base, met: make(chan struct{}), window: 750 * time.Millisecond}
	uc := usecase.NewSpecificationUseCase(repo, repository.NewTransactionManager(db), publisher.NewOutboxPublisher())

	patch := func(id, target string) error {
		rels := []domain.Relationship{dep(target)}
		_, err := uc.Patch(context.Background(), id, domain.SpecificationPatch{Relationships: &rels})
		return err
	}
	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); errs[0] = patch("a", "b") }()
	go func() { defer wg.Done(); errs[1] = patch("b", "a") }()
	wg.Wait()

	failed := 0
	for _, err := range errs {
		if err != nil {
			failed++
			assert.True(t, domain.IsValidation(err), "the loser is refused as a cycle, got %v", err)
		}
	}
	assert.Equal(t, 1, failed, "exactly one patch succeeds: %v", errs)

	a, err := base.Get(context.Background(), "a")
	require.NoError(t, err)
	b, err := base.Get(context.Background(), "b")
	require.NoError(t, err)
	assert.Equal(t, 1, len(a.Relationships)+len(b.Relationships), "the graph holds one edge, not a cycle")
}

func TestConcurrentPatches_OfTheSameRowDoNotLoseAnUpdate(t *testing.T) {
	db := newDB(t)
	base := repository.NewSpecificationRepo(db)
	mustCreate(t, db, base, spec("a", "A", domain.TypeCFS), spec("r", "R", domain.TypeRFS))
	repo := &meetingRepo{SpecificationRepository: base, met: make(chan struct{}), window: 750 * time.Millisecond}
	uc := usecase.NewSpecificationUseCase(repo, repository.NewTransactionManager(db), publisher.NewOutboxPublisher())

	desc, status := "new description", domain.StatusRetired
	rels := []domain.Relationship{dep("r")}
	var wg sync.WaitGroup
	var errs [2]error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = uc.Patch(context.Background(), "a", domain.SpecificationPatch{Description: &desc})
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = uc.Patch(context.Background(), "a", domain.SpecificationPatch{LifecycleStatus: &status, Relationships: &rels})
	}()
	wg.Wait()
	require.NoError(t, errors.Join(errs[:]...))

	got, err := base.Get(context.Background(), "a")
	require.NoError(t, err)
	assert.Equal(t, desc, got.Description, "the description patch survives the other one")
	assert.Equal(t, status, got.LifecycleStatus)
	assert.Len(t, got.Relationships, 1)
}
