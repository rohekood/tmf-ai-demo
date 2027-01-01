package usecase_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/promotion/internal/core/domain"
	"tmf/services/promotion/internal/core/ports"
	"tmf/services/promotion/internal/usecase"
)

const offering = "5b7e0d0a-0000-4000-8000-000000000001"

// fakeRepo keeps promotions in memory and records how they were read and written.
type fakeRepo struct {
	byID      map[string]domain.Promotion
	locked    []string
	filter    ports.ListFilter
	failWith  error
	inTx      *bool
	txWrites  int
	listTotal int
}

func newRepo() *fakeRepo { return &fakeRepo{byID: map[string]domain.Promotion{}} }

func (f *fakeRepo) write(ctx context.Context) error {
	f.txWrites++
	if f.inTx != nil && !*f.inTx {
		return errors.New("write outside the transaction")
	}
	return f.failWith
}

func (f *fakeRepo) Create(ctx context.Context, p *domain.Promotion) error {
	if err := f.write(ctx); err != nil {
		return err
	}
	f.byID[p.ID] = *p
	return nil
}

func (f *fakeRepo) Get(_ context.Context, id string) (*domain.Promotion, error) {
	p, ok := f.byID[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return &p, nil
}

func (f *fakeRepo) GetForUpdate(ctx context.Context, id string) (*domain.Promotion, error) {
	f.locked = append(f.locked, id)
	return f.Get(ctx, id)
}

func (f *fakeRepo) List(_ context.Context, filter ports.ListFilter) ([]*domain.Promotion, int, error) {
	f.filter = filter
	if f.failWith != nil {
		return nil, 0, f.failWith
	}
	return []*domain.Promotion{{ID: "x"}}, f.listTotal, nil
}

func (f *fakeRepo) Update(ctx context.Context, p *domain.Promotion) error {
	if err := f.write(ctx); err != nil {
		return err
	}
	f.byID[p.ID] = *p
	return nil
}

func (f *fakeRepo) Delete(ctx context.Context, id string) error {
	if err := f.write(ctx); err != nil {
		return err
	}
	if _, ok := f.byID[id]; !ok {
		return domain.ErrNotFound
	}
	delete(f.byID, id)
	return nil
}

// fakeTM runs fn and marks the repository as inside a transaction meanwhile.
type fakeTM struct {
	repo *fakeRepo
	runs int
	err  error
}

func (m *fakeTM) Run(ctx context.Context, fn func(context.Context) error) error {
	m.runs++
	if m.err != nil {
		return m.err
	}
	in := true
	m.repo.inTx = &in
	defer func() { out := false; m.repo.inTx = &out }()
	return fn(ctx)
}

func setup(now time.Time) (*usecase.PromotionUseCase, *fakeRepo, *fakeTM) {
	repo := newRepo()
	tm := &fakeTM{repo: repo}
	uc := usecase.NewPromotionUseCase(repo, tm,
		usecase.WithClock(func() time.Time { return now }), usecase.WithIDGenerator(func() string { return "p-1" }))
	return uc, repo, tm
}

func draft() domain.Promotion {
	return domain.Promotion{Name: "Winter 15", Patterns: []domain.Pattern{{Actions: []domain.Action{
		{Type: domain.ActionPercentage, Value: "15", OfferingID: offering}}}}}
}

func TestCreate_DefaultsStampsAndStoresInATransaction(t *testing.T) {
	now := time.Date(2027, 1, 2, 3, 4, 5, 123456789, time.FixedZone("x", 3600))
	uc, repo, tm := setup(now)
	in := draft()
	in.ID = "client-chosen"

	got, err := uc.Create(context.Background(), in)

	require.NoError(t, err)
	assert.Equal(t, "p-1", got.ID, "the id is assigned by the service")
	assert.Equal(t, domain.StatusDraft, got.LifecycleStatus)
	assert.Equal(t, domain.TypeDiscount, got.PromotionType)
	assert.Equal(t, time.Date(2027, 1, 2, 2, 4, 5, 123456000, time.UTC), got.LastUpdate, "UTC, microseconds")
	assert.Equal(t, *got, repo.byID["p-1"])
	assert.Equal(t, 1, tm.runs)
}

func TestCreate_InvalidPromotionStoresNothing(t *testing.T) {
	uc, repo, tm := setup(time.Now())
	in := draft()
	in.Patterns[0].Actions[0].Type = "voucher"

	_, err := uc.Create(context.Background(), in)

	require.Error(t, err)
	assert.True(t, domain.IsValidation(err))
	assert.Empty(t, repo.byID)
	assert.Zero(t, tm.runs, "validation runs before a transaction is opened")
}

func TestCreate_ReportsStorageAndTransactionFailures(t *testing.T) {
	uc, repo, _ := setup(time.Now())
	repo.failWith = errors.New("disk full")
	_, err := uc.Create(context.Background(), draft())
	assert.ErrorContains(t, err, "disk full")

	uc, _, tm := setup(time.Now())
	tm.err = errors.New("begin failed")
	_, err = uc.Create(context.Background(), draft())
	assert.ErrorContains(t, err, "begin failed")
}

func TestGetAndList_ReadThroughTheRepository(t *testing.T) {
	uc, repo, _ := setup(time.Now())
	repo.listTotal = 7
	_, err := uc.Get(context.Background(), "missing")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	f := ports.ListFilter{LifecycleStatus: "release", Offset: 5, Limit: 10}
	list, total, err := uc.List(context.Background(), f)
	require.NoError(t, err)
	assert.Len(t, list, 1)
	assert.Equal(t, 7, total)
	assert.Equal(t, f, repo.filter)

	repo.failWith = errors.New("boom")
	_, _, err = uc.List(context.Background(), f)
	assert.ErrorContains(t, err, "boom")
}

func TestPatch_LocksAppliesStampsAndStores(t *testing.T) {
	created := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	uc, repo, _ := setup(created)
	_, err := uc.Create(context.Background(), draft())
	require.NoError(t, err)

	later := created.Add(time.Hour)
	uc2 := usecase.NewPromotionUseCase(repo, &fakeTM{repo: repo}, usecase.WithClock(func() time.Time { return later }))
	status, name := domain.StatusRelease, "Renamed"
	got, err := uc2.Patch(context.Background(), "p-1", domain.Patch{LifecycleStatus: &status, Name: &name})

	require.NoError(t, err)
	assert.Equal(t, []string{"p-1"}, repo.locked, "the row is read with a lock")
	assert.Equal(t, "Renamed", got.Name)
	assert.Equal(t, domain.StatusRelease, got.LifecycleStatus)
	assert.Equal(t, later, got.LastUpdate)
	assert.Equal(t, *got, repo.byID["p-1"])
}

func TestPatch_Failures(t *testing.T) {
	uc, repo, _ := setup(time.Now())
	_, err := uc.Patch(context.Background(), "missing", domain.Patch{})
	assert.ErrorIs(t, err, domain.ErrNotFound)

	_, err = uc.Create(context.Background(), draft())
	require.NoError(t, err)
	before := repo.byID["p-1"]

	bad := "voucher"
	_, err = uc.Patch(context.Background(), "p-1", domain.Patch{PromotionType: &bad})
	require.Error(t, err)
	assert.True(t, domain.IsValidation(err), "the patched result is validated")
	assert.Equal(t, before, repo.byID["p-1"], "nothing is stored")

	repo.failWith = errors.New("disk full")
	name := "x"
	_, err = uc.Patch(context.Background(), "p-1", domain.Patch{Name: &name})
	assert.ErrorContains(t, err, "disk full")
}

func TestPatch_RetirementIsTerminal(t *testing.T) {
	uc, repo, _ := setup(time.Now())
	in := draft()
	in.LifecycleStatus = domain.StatusRetirement
	_, err := uc.Create(context.Background(), in)
	require.NoError(t, err)

	status := domain.StatusRelease
	_, err = uc.Patch(context.Background(), "p-1", domain.Patch{LifecycleStatus: &status})

	require.Error(t, err)
	assert.True(t, domain.IsValidation(err))
	assert.Equal(t, domain.StatusRetirement, repo.byID["p-1"].LifecycleStatus)
}

func TestDelete(t *testing.T) {
	uc, repo, _ := setup(time.Now())
	_, err := uc.Create(context.Background(), draft())
	require.NoError(t, err)

	require.NoError(t, uc.Delete(context.Background(), "p-1"))
	assert.Empty(t, repo.byID)
	assert.ErrorIs(t, uc.Delete(context.Background(), "p-1"), domain.ErrNotFound)
}

func TestNewPromotionUseCase_DefaultsToTheRealClockAndRandomIDs(t *testing.T) {
	repo := newRepo()
	uc := usecase.NewPromotionUseCase(repo, &fakeTM{repo: repo})
	got, err := uc.Create(context.Background(), draft())
	require.NoError(t, err)
	assert.Len(t, got.ID, 36, "a uuid")
	assert.WithinDuration(t, time.Now(), got.LastUpdate, time.Minute)
}
