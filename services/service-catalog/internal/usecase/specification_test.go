package usecase_test

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-catalog/internal/core/domain"
	"tmf/services/service-catalog/internal/core/ports"
	"tmf/services/service-catalog/internal/usecase"
)

// memRepo is an in-memory SpecificationRepository; each *Err field makes that method fail.
type memRepo struct {
	specs                                            map[string]domain.ServiceSpecification
	createErr, getErr, listErr, updateErr, deleteErr error
	lockErr                                          error
	locks                                            int // LockWrites calls
	getAfter                                         int // fail Get with getErr only from this call on (0 = always when set)
	gets                                             int
}

func newMemRepo(specs ...domain.ServiceSpecification) *memRepo {
	r := &memRepo{specs: map[string]domain.ServiceSpecification{}}
	for _, s := range specs {
		r.specs[s.ID] = s
	}
	return r
}

func (r *memRepo) Create(_ context.Context, s *domain.ServiceSpecification) error {
	if r.createErr != nil {
		return r.createErr
	}
	r.specs[s.ID] = *s
	return nil
}

func (r *memRepo) Get(_ context.Context, id string) (*domain.ServiceSpecification, error) {
	r.gets++
	if r.getErr != nil && r.gets > r.getAfter {
		return nil, r.getErr
	}
	s, ok := r.specs[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	return &s, nil
}

func (r *memRepo) List(_ context.Context, f ports.ListFilter) ([]*domain.ServiceSpecification, int, error) {
	if r.listErr != nil {
		return nil, 0, r.listErr
	}
	var out []*domain.ServiceSpecification
	for _, s := range r.specs {
		s := s
		out = append(out, &s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, len(out), nil
}

func (r *memRepo) Update(_ context.Context, s *domain.ServiceSpecification) error {
	if r.updateErr != nil {
		return r.updateErr
	}
	r.specs[s.ID] = *s
	return nil
}

func (r *memRepo) LockWrites(context.Context) error {
	r.locks++
	return r.lockErr
}

func (r *memRepo) Delete(_ context.Context, id string) error {
	if r.deleteErr != nil {
		return r.deleteErr
	}
	delete(r.specs, id)
	return nil
}

type fakeTM struct{ err error }

func (t fakeTM) Run(ctx context.Context, fn func(context.Context) error) error {
	if t.err != nil {
		return t.err
	}
	return fn(ctx)
}

var fixedNow = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

// memEvents records the events published; err makes every publish fail.
type memEvents struct {
	got []string // "created:<id>", "updated:<id>", "deleted:<id>@<time>"
	err error
}

func (e *memEvents) PublishSpecificationCreated(_ context.Context, s domain.ServiceSpecification) error {
	e.got = append(e.got, "created:"+s.ID+":"+s.Name)
	return e.err
}

func (e *memEvents) PublishSpecificationUpdated(_ context.Context, s domain.ServiceSpecification) error {
	e.got = append(e.got, "updated:"+s.ID+":"+s.Description)
	return e.err
}

func (e *memEvents) PublishSpecificationDeleted(_ context.Context, id string, at time.Time) error {
	e.got = append(e.got, "deleted:"+id+"@"+at.Format(time.RFC3339))
	return e.err
}

func newUC(repo *memRepo) *usecase.SpecificationUseCase { return newUCWith(repo, &memEvents{}) }

func newUCWith(repo *memRepo, ev *memEvents) *usecase.SpecificationUseCase {
	return usecase.NewSpecificationUseCase(repo, fakeTM{}, ev, usecase.WithClock(func() time.Time { return fixedNow }),
		usecase.WithIDGenerator(func() string { return "generated-id" }))
}

func rfs(id string, rels ...domain.Relationship) domain.ServiceSpecification {
	return domain.ServiceSpecification{ID: id, Name: id, Type: domain.TypeRFS, Version: "1.0",
		LifecycleStatus: domain.StatusActive, Relationships: rels}
}

func cfs(id string, rels ...domain.Relationship) domain.ServiceSpecification {
	s := rfs(id, rels...)
	s.Type = domain.TypeCFS
	return s
}

func dep(id string) domain.Relationship {
	return domain.Relationship{ID: id, RelationshipType: domain.RelDependency}
}

func TestNewSpecificationUseCase_DefaultsToTheRealClockAndUUIDs(t *testing.T) {
	uc := usecase.NewSpecificationUseCase(newMemRepo(), fakeTM{}, &memEvents{})
	created, err := uc.Create(context.Background(), domain.ServiceSpecification{Name: "n", Type: domain.TypeCFS})
	require.NoError(t, err)
	assert.Len(t, created.ID, 36, "a random UUID")
	assert.WithinDuration(t, time.Now(), created.LastUpdate, time.Minute)
}

func TestCreate_AssignsIDAndDefaultsAndStoresTheSpecification(t *testing.T) {
	repo := newMemRepo(rfs("RFS_GPON"))
	uc := newUC(repo)

	created, err := uc.Create(context.Background(), domain.ServiceSpecification{
		ID: "client-chosen", Name: "HSI", Type: domain.TypeCFS, Relationships: []domain.Relationship{dep("RFS_GPON")},
	})

	require.NoError(t, err)
	assert.Equal(t, "generated-id", created.ID, "the id is server-assigned")
	assert.Equal(t, "1.0", created.Version)
	assert.Equal(t, domain.StatusInDesign, created.LifecycleStatus)
	assert.Equal(t, fixedNow, created.LastUpdate)
	assert.Equal(t, *created, repo.specs["generated-id"])
}

func TestCreate_Failures(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name  string
		repo  *memRepo
		tm    fakeTM
		spec  domain.ServiceSpecification
		check func(t *testing.T, err error)
	}{
		{"invalid", newMemRepo(), fakeTM{}, domain.ServiceSpecification{Type: domain.TypeCFS},
			func(t *testing.T, err error) { assert.True(t, domain.IsValidation(err)) }},
		{"relationship target missing", newMemRepo(), fakeTM{},
			domain.ServiceSpecification{Name: "x", Type: domain.TypeCFS, Relationships: []domain.Relationship{dep("nope")}},
			func(t *testing.T, err error) {
				assert.True(t, domain.IsValidation(err))
				assert.Contains(t, err.Error(), `serviceSpecRelationship[0]: specification "nope" does not exist`)
			}},
		{"resource facing to customer facing", newMemRepo(cfs("c1")), fakeTM{},
			domain.ServiceSpecification{Name: "x", Type: domain.TypeRFS, Relationships: []domain.Relationship{dep("c1")}},
			func(t *testing.T, err error) { assert.True(t, domain.IsValidation(err)) }},
		{"target lookup fails", func() *memRepo { r := newMemRepo(rfs("r1")); r.getErr = boom; return r }(), fakeTM{},
			domain.ServiceSpecification{Name: "x", Type: domain.TypeCFS, Relationships: []domain.Relationship{dep("r1")}},
			func(t *testing.T, err error) { assert.ErrorIs(t, err, boom) }},
		{"duplicate", func() *memRepo { r := newMemRepo(); r.createErr = domain.ErrAlreadyExists; return r }(), fakeTM{},
			domain.ServiceSpecification{Name: "x", Type: domain.TypeCFS},
			func(t *testing.T, err error) { assert.ErrorIs(t, err, domain.ErrAlreadyExists) }},
		{"transaction fails", newMemRepo(), fakeTM{err: boom}, domain.ServiceSpecification{Name: "x", Type: domain.TypeCFS},
			func(t *testing.T, err error) { assert.ErrorIs(t, err, boom) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			uc := usecase.NewSpecificationUseCase(tc.repo, tc.tm, &memEvents{})
			got, err := uc.Create(context.Background(), tc.spec)
			require.Error(t, err)
			assert.Nil(t, got)
			tc.check(t, err)
		})
	}
}

func TestGetListDelete_DelegateToTheRepository(t *testing.T) {
	boom := errors.New("boom")
	repo := newMemRepo(cfs("a"), rfs("b"))
	uc := newUC(repo)
	ctx := context.Background()

	got, err := uc.Get(ctx, "a")
	require.NoError(t, err)
	assert.Equal(t, "a", got.ID)
	_, err = uc.Get(ctx, "zzz")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	list, total, err := uc.List(ctx, ports.ListFilter{})
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	assert.Len(t, list, 2)
	repo.listErr = boom
	_, _, err = uc.List(ctx, ports.ListFilter{})
	assert.ErrorIs(t, err, boom)

	require.NoError(t, uc.Delete(ctx, "a"))
	assert.NotContains(t, repo.specs, "a")
	repo.deleteErr = domain.ErrInUse
	assert.ErrorIs(t, uc.Delete(ctx, "b"), domain.ErrInUse)
}

func TestPatch_AppliesTheChangeAndStampsLastUpdate(t *testing.T) {
	repo := newMemRepo(rfs("r1"), cfs("c1"))
	uc := newUC(repo)
	rels := []domain.Relationship{dep("r1")}
	status := domain.StatusRetired

	got, err := uc.Patch(context.Background(), "c1", domain.SpecificationPatch{Relationships: &rels, LifecycleStatus: &status})

	require.NoError(t, err)
	assert.Equal(t, domain.StatusRetired, got.LifecycleStatus)
	assert.Equal(t, rels, got.Relationships)
	assert.Equal(t, fixedNow, got.LastUpdate)
	assert.Equal(t, *got, repo.specs["c1"])
}

func TestPatch_AllowsTheSameTypeToBeRestated(t *testing.T) {
	uc := newUC(newMemRepo(cfs("c1")))
	same := domain.TypeCFS
	_, err := uc.Patch(context.Background(), "c1", domain.SpecificationPatch{Type: &same})
	assert.NoError(t, err)
}

func TestPatch_Failures(t *testing.T) {
	boom := errors.New("boom")
	other := domain.TypeRFS
	empty := ""
	selfRels := []domain.Relationship{dep("c1")}
	toMissing := []domain.Relationship{dep("nope")}

	tests := []struct {
		name  string
		repo  *memRepo
		tm    fakeTM
		id    string
		patch domain.SpecificationPatch
		check func(t *testing.T, err error)
	}{
		{"not found", newMemRepo(), fakeTM{}, "c1", domain.SpecificationPatch{},
			func(t *testing.T, err error) { assert.ErrorIs(t, err, domain.ErrNotFound) }},
		{"type change", newMemRepo(cfs("c1")), fakeTM{}, "c1", domain.SpecificationPatch{Type: &other},
			func(t *testing.T, err error) {
				assert.True(t, domain.IsValidation(err))
				assert.Contains(t, err.Error(), "@type cannot be changed")
			}},
		{"invalid result", newMemRepo(cfs("c1")), fakeTM{}, "c1", domain.SpecificationPatch{Name: &empty},
			func(t *testing.T, err error) { assert.True(t, domain.IsValidation(err)) }},
		{"self relationship", newMemRepo(cfs("c1")), fakeTM{}, "c1", domain.SpecificationPatch{Relationships: &selfRels},
			func(t *testing.T, err error) { assert.True(t, domain.IsValidation(err)) }},
		{"missing target", newMemRepo(cfs("c1")), fakeTM{}, "c1", domain.SpecificationPatch{Relationships: &toMissing},
			func(t *testing.T, err error) { assert.True(t, domain.IsValidation(err)) }},
		{"dependency cycle", newMemRepo(rfs("a"), rfs("b", dep("a"))), fakeTM{}, "a", domain.SpecificationPatch{Relationships: &[]domain.Relationship{dep("b")}},
			func(t *testing.T, err error) {
				assert.True(t, domain.IsValidation(err))
				assert.Contains(t, err.Error(), "dependency cycle")
			}},
		{"longer dependency cycle", newMemRepo(rfs("a"), rfs("b", dep("c")), rfs("c", dep("a"))), fakeTM{}, "a",
			domain.SpecificationPatch{Relationships: &[]domain.Relationship{dep("b")}},
			func(t *testing.T, err error) { assert.Contains(t, err.Error(), "dependency cycle") }},
		{"lookup fails while walking the dependencies", func() *memRepo {
			r := newMemRepo(rfs("a"), rfs("b", dep("a")), rfs("z"))
			r.getErr, r.getAfter = boom, 2 // current + target succeed, the walk's lookup fails
			return r
		}(), fakeTM{}, "z", domain.SpecificationPatch{Relationships: &[]domain.Relationship{dep("b")}},
			func(t *testing.T, err error) { assert.ErrorIs(t, err, boom) }},
		{"update fails", func() *memRepo { r := newMemRepo(cfs("c1")); r.updateErr = boom; return r }(), fakeTM{}, "c1", domain.SpecificationPatch{},
			func(t *testing.T, err error) { assert.ErrorIs(t, err, boom) }},
		{"transaction fails", newMemRepo(cfs("c1")), fakeTM{err: boom}, "c1", domain.SpecificationPatch{},
			func(t *testing.T, err error) { assert.ErrorIs(t, err, boom) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			uc := usecase.NewSpecificationUseCase(tc.repo, tc.tm, &memEvents{})
			got, err := uc.Patch(context.Background(), tc.id, tc.patch)
			require.Error(t, err)
			assert.Nil(t, got)
			tc.check(t, err)
		})
	}
}

func TestPatch_MutualNonDependencyRelationshipsAreNotACycle(t *testing.T) {
	excl := domain.Relationship{ID: "a", RelationshipType: domain.RelExclusivity}
	repo := newMemRepo(rfs("a"), rfs("b", excl))
	uc := newUC(repo)
	rels := []domain.Relationship{{ID: "b", RelationshipType: domain.RelExclusivity}}

	_, err := uc.Patch(context.Background(), "a", domain.SpecificationPatch{Relationships: &rels})

	assert.NoError(t, err, "exclusivity is symmetric by nature")
}

func TestPatch_ADiamondOfDependenciesIsNotACycle(t *testing.T) {
	// top -> mid -> left, right; left -> bottom; right -> bottom: one walk reaches bottom twice, which
	// the visited set must tolerate.
	repo := newMemRepo(rfs("bottom"), rfs("left", dep("bottom")), rfs("right", dep("bottom")),
		rfs("mid", dep("left"), dep("right")), cfs("top"))
	uc := newUC(repo)
	rels := []domain.Relationship{dep("mid")}

	_, err := uc.Patch(context.Background(), "top", domain.SpecificationPatch{Relationships: &rels})

	assert.NoError(t, err)
}

func TestPatch_OnlyDependenciesAreFollowedWhenLookingForACycle(t *testing.T) {
	// b is exclusive with a (not a dependency) and depends on c: the walk must skip the first and follow the second.
	repo := newMemRepo(rfs("a"), rfs("c"),
		rfs("b", domain.Relationship{ID: "a", RelationshipType: domain.RelExclusivity}, dep("c")))
	uc := newUC(repo)
	rels := []domain.Relationship{dep("b")}

	_, err := uc.Patch(context.Background(), "a", domain.SpecificationPatch{Relationships: &rels})

	assert.NoError(t, err)
}

func TestWrites_TakeTheWriteLockWhereTheyReadTheGraphOrTheRow(t *testing.T) {
	ctx := context.Background()
	repo := newMemRepo(rfs("r1"), cfs("c1"))
	uc := newUC(repo)

	_, err := uc.Create(ctx, cfs("ignored"))
	require.NoError(t, err)
	assert.Equal(t, 0, repo.locks, "a create with no relationship reads no graph")

	_, err = uc.Create(ctx, cfs("ignored", dep("r1")))
	require.NoError(t, err)
	assert.Equal(t, 1, repo.locks)

	status := domain.StatusRetired
	_, err = uc.Patch(ctx, "c1", domain.SpecificationPatch{LifecycleStatus: &status})
	require.NoError(t, err)
	assert.Equal(t, 2, repo.locks, "every patch locks: it replaces the row it read")
}

func TestWrites_FailWhenTheLockCannotBeTaken(t *testing.T) {
	boom := errors.New("lock failed")
	repo := newMemRepo(rfs("r1"), cfs("c1"))
	repo.lockErr = boom
	uc := newUC(repo)

	_, err := uc.Create(context.Background(), cfs("ignored", dep("r1")))
	assert.ErrorIs(t, err, boom)
	status := domain.StatusRetired
	_, err = uc.Patch(context.Background(), "c1", domain.SpecificationPatch{LifecycleStatus: &status})
	assert.ErrorIs(t, err, boom)
	assert.Equal(t, domain.StatusActive, repo.specs["c1"].LifecycleStatus, "nothing was written")
}

func TestWrites_RecordOneEventEach(t *testing.T) {
	ctx := context.Background()
	ev := &memEvents{}
	uc := newUCWith(newMemRepo(), ev)

	_, err := uc.Create(ctx, domain.ServiceSpecification{Name: "Voice", Type: domain.TypeCFS})
	require.NoError(t, err)
	desc := "patched"
	_, err = uc.Patch(ctx, "generated-id", domain.SpecificationPatch{Description: &desc})
	require.NoError(t, err)
	require.NoError(t, uc.Delete(ctx, "generated-id"))

	assert.Equal(t, []string{"created:generated-id:Voice", "updated:generated-id:patched", "deleted:generated-id@2026-12-24T10:00:00Z"}, ev.got)
}

func TestFailedWrites_RecordNoEvent(t *testing.T) {
	ctx := context.Background()
	ev := &memEvents{}
	repo := newMemRepo(cfs("c1"))
	uc := newUCWith(repo, ev)

	_, err := uc.Create(ctx, domain.ServiceSpecification{Type: domain.TypeCFS}) // no name
	assert.Error(t, err)
	repo.createErr = domain.ErrAlreadyExists
	_, err = uc.Create(ctx, domain.ServiceSpecification{Name: "dup", Type: domain.TypeCFS})
	assert.Error(t, err)
	repo.updateErr = domain.ErrNotFound
	_, err = uc.Patch(ctx, "c1", domain.SpecificationPatch{})
	assert.Error(t, err)
	repo.deleteErr = domain.ErrInUse
	assert.Error(t, uc.Delete(ctx, "c1"))

	assert.Empty(t, ev.got)
}

// A write whose event cannot be recorded fails (the real transaction manager then rolls the write
// back with it).
func TestWrites_FailWhenTheEventCannotBeRecorded(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("outbox unavailable")
	uc := newUCWith(newMemRepo(cfs("c1")), &memEvents{err: boom})

	_, err := uc.Create(ctx, domain.ServiceSpecification{Name: "x", Type: domain.TypeCFS})
	assert.ErrorIs(t, err, boom)
	_, err = uc.Patch(ctx, "c1", domain.SpecificationPatch{})
	assert.ErrorIs(t, err, boom)
	assert.ErrorIs(t, uc.Delete(ctx, "c1"), boom)
}
