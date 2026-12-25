package repository_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/service-catalog/internal/adapter/repository"
	"tmf/services/service-catalog/internal/core/domain"
	"tmf/services/service-catalog/internal/core/ports"
)

// run executes fn under TransactionManager.Run, the only way a write reaches the repository.
func run(t *testing.T, db *gorm.DB, fn func(ctx context.Context) error) error {
	t.Helper()
	return repository.NewTransactionManager(db).Run(context.Background(), fn)
}

func spec(id, name string, typ string, rels ...domain.Relationship) *domain.ServiceSpecification {
	return &domain.ServiceSpecification{
		ID: id, Name: name, Version: "1.0", Type: typ, LifecycleStatus: domain.StatusActive,
		LastUpdate: time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC), Relationships: rels,
	}
}

func dep(id string) domain.Relationship {
	return domain.Relationship{ID: id, RelationshipType: domain.RelDependency}
}

func mustCreate(t *testing.T, db *gorm.DB, repo *repository.SpecificationRepo, specs ...*domain.ServiceSpecification) {
	t.Helper()
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		for _, s := range specs {
			if err := repo.Create(ctx, s); err != nil {
				return err
			}
		}
		return nil
	}))
}

func TestMigrations_SeedTheBroadbandSpecifications(t *testing.T) {
	db := newDB(t)
	repo := repository.NewSpecificationRepo(db)

	cfs, err := repo.Get(context.Background(), "CFS_HSI")
	require.NoError(t, err)
	assert.Equal(t, "High Speed Internet CFS", cfs.Name)
	assert.Equal(t, domain.TypeCFS, cfs.Type)
	assert.Equal(t, domain.StatusActive, cfs.LifecycleStatus)
	assert.Equal(t, "1.0", cfs.Version)
	names := []string{}
	for _, c := range cfs.Characteristics {
		names = append(names, c.Name)
		assert.NotEmpty(t, c.Description)
		assert.Equal(t, "string", c.ValueType)
	}
	assert.Equal(t, []string{"ProfileID", "VlanID", "QoS", "SiteID"}, names)
	assert.Equal(t, []string{"PO_FIBER_1G_BUNDLE", "PO_FIBER_SERVICE"}, cfs.ProductOfferings, "the seeded offering to CFS link")
	require.Len(t, cfs.Relationships, 1)
	assert.Equal(t, "RFS_GPON", cfs.Relationships[0].ID)
	assert.Equal(t, domain.RelDependency, cfs.Relationships[0].RelationshipType)

	rfs, err := repo.Get(context.Background(), "RFS_GPON")
	require.NoError(t, err)
	assert.Equal(t, "GPON Port Service", rfs.Name)
	assert.Equal(t, domain.TypeRFS, rfs.Type)
	assert.Equal(t, "OltID", rfs.Characteristics[0].Name)
	assert.Equal(t, "SlotPort", rfs.Characteristics[1].Name)
	assert.Empty(t, rfs.Relationships)
}

// A Device offering (the Wifi 6 router) is delivered by RFS_CPE, linked straight to the offering
// (docs/ANALYSIS_BROADBAND.md s.5.2 step 4): order decomposition turns it into one RFS item.
func TestMigrations_SeedTheCPESpecificationLinkedToTheRouterOffering(t *testing.T) {
	db := newDB(t)
	repo := repository.NewSpecificationRepo(db)

	cpe, err := repo.Get(context.Background(), "RFS_CPE")
	require.NoError(t, err)
	assert.Equal(t, "Customer Premises Equipment Service", cpe.Name)
	assert.Equal(t, domain.TypeRFS, cpe.Type)
	assert.Equal(t, domain.StatusActive, cpe.LifecycleStatus)
	assert.Equal(t, "1.0", cpe.Version)
	assert.Equal(t, []string{"PO_WIFI6_ROUTER"}, cpe.ProductOfferings)
	assert.Empty(t, cpe.Relationships)
	require.Len(t, cpe.Characteristics, 1)
	assert.Equal(t, "DeviceModel", cpe.Characteristics[0].Name)

	cfs, err := repo.Get(context.Background(), "CFS_HSI")
	require.NoError(t, err)
	assert.Equal(t, []string{"PO_FIBER_1G_BUNDLE", "PO_FIBER_SERVICE"}, cfs.ProductOfferings, "the router link does not touch the Fiber links")
}

func TestMigrate_IsIdempotentAndReportsFailures(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Migrate(url), "a second run has nothing to apply")

	assert.ErrorContains(t, repository.Migrate("postgres://nobody@127.0.0.1:1/none?sslmode=disable"), "failed to initialize migrations")

	restore := repository.SetNewSource(func() (source.Driver, error) { return nil, errors.New("no files") })
	defer restore()
	assert.ErrorContains(t, repository.Migrate(url), "failed to read the embedded migrations")
}

func TestMigrate_ReportsAConflictingSchema(t *testing.T) {
	url := newDatabaseURL(t)
	db := openDB(t, url)
	require.NoError(t, db.Exec("CREATE TABLE service_specifications (id int)").Error)
	assert.ErrorContains(t, repository.Migrate(url), "failed to run migrations")
}

func TestCreateAndGet_RoundTripEveryField(t *testing.T) {
	db := newDB(t)
	repo := repository.NewSpecificationRepo(db)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC)
	want := &domain.ServiceSpecification{
		ID: "CFS_VOIP", Name: "Voice CFS", Description: "voice", Version: "2.1", Type: domain.TypeCFS,
		LifecycleStatus: domain.StatusLaunched, IsBundle: true,
		ValidFor:   domain.TimePeriod{StartDateTime: &start, EndDateTime: &end},
		LastUpdate: time.Date(2026, 12, 24, 9, 30, 0, 0, time.UTC),
		Characteristics: []domain.Characteristic{
			{Name: "Number", Description: "E.164", ValueType: "string", Configurable: true},
			{Name: "Codec", ValueType: "string"}},
		Relationships: []domain.Relationship{
			{ID: "RFS_GPON", Name: "carried over", RelationshipType: domain.RelDependency, Role: "access"},
			{ID: "CFS_HSI", RelationshipType: domain.RelExclusivity}},
		ProductOfferings: []string{"PO_VOICE", "PO_VOICE_BUNDLE"},
	}

	mustCreate(t, db, repo, want)
	got, err := repo.Get(context.Background(), "CFS_VOIP")

	require.NoError(t, err)
	assert.Equal(t, want, got, "relationships come back in the order they were written")
}

func TestCreate_WithNoCharacteristicsOrRelationshipsRoundTripsEmptyLists(t *testing.T) {
	db := newDB(t)
	repo := repository.NewSpecificationRepo(db)
	mustCreate(t, db, repo, spec("bare", "Bare", domain.TypeRFS))

	got, err := repo.Get(context.Background(), "bare")

	require.NoError(t, err)
	assert.Empty(t, got.Characteristics)
	assert.Empty(t, got.Relationships)
	assert.NotNil(t, got.Characteristics)
	assert.NotNil(t, got.Relationships)
	assert.NotNil(t, got.ProductOfferings)
	assert.Empty(t, got.ProductOfferings)
}

func TestOfferingLinks_AnOfferingIsLinkedToOneSpecificationAtMost(t *testing.T) {
	db := newDB(t)
	repo := repository.NewSpecificationRepo(db)
	voice := spec("voice", "Voice", domain.TypeCFS)
	voice.ProductOfferings = []string{"PO_VOICE"}
	mustCreate(t, db, repo, voice)

	taken := spec("other", "Other", domain.TypeCFS)
	taken.ProductOfferings = []string{"PO_FIBER_1G_BUNDLE"}
	err := run(t, db, func(ctx context.Context) error { return repo.Create(ctx, taken) })
	assert.ErrorIs(t, err, domain.ErrOfferingLinked, "PO_FIBER_1G_BUNDLE is seeded on CFS_HSI")

	clash := spec("voice", "Voice", domain.TypeCFS)
	clash.ProductOfferings = []string{"PO_VOICE", "PO_NEW"}
	clash.LastUpdate = clash.LastUpdate.Add(time.Hour)
	assert.NoError(t, run(t, db, func(ctx context.Context) error { return repo.Update(ctx, clash) }),
		"a specification may keep its own links when it is updated")
	got, err := repo.Get(context.Background(), "voice")
	require.NoError(t, err)
	assert.Equal(t, []string{"PO_VOICE", "PO_NEW"}, got.ProductOfferings)

	steal := spec("voice", "Voice", domain.TypeCFS)
	steal.ProductOfferings = []string{"PO_FIBER_SERVICE"}
	err = run(t, db, func(ctx context.Context) error { return repo.Update(ctx, steal) })
	assert.ErrorIs(t, err, domain.ErrOfferingLinked)

	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.Delete(ctx, "voice") }))
	var left int64
	require.NoError(t, db.Raw("SELECT count(*) FROM service_specification_offerings WHERE spec_id = 'voice'").Scan(&left).Error)
	assert.Zero(t, left, "deleting a specification drops its links")
}

func TestList_ReturnsTheProductOfferingsOfEachSpecification(t *testing.T) {
	db := newDB(t)
	repo := repository.NewSpecificationRepo(db)
	specs, _, err := repo.List(context.Background(), ports.ListFilter{Name: "High Speed Internet CFS", Limit: 10})
	require.NoError(t, err)
	require.Len(t, specs, 1)
	assert.Equal(t, []string{"PO_FIBER_1G_BUNDLE", "PO_FIBER_SERVICE"}, specs[0].ProductOfferings)
}

func TestCreate_Conflicts(t *testing.T) {
	db := newDB(t)
	repo := repository.NewSpecificationRepo(db)

	sameNameAndVersion := spec("other-id", "High Speed Internet CFS", domain.TypeCFS)
	assert.ErrorIs(t, run(t, db, func(ctx context.Context) error { return repo.Create(ctx, sameNameAndVersion) }), domain.ErrAlreadyExists)

	sameID := spec("CFS_HSI", "Another name", domain.TypeCFS)
	assert.ErrorIs(t, run(t, db, func(ctx context.Context) error { return repo.Create(ctx, sameID) }), domain.ErrAlreadyExists)

	newVersion := spec("hsi-v2", "High Speed Internet CFS", domain.TypeCFS)
	newVersion.Version = "2.0"
	assert.NoError(t, run(t, db, func(ctx context.Context) error { return repo.Create(ctx, newVersion) }), "another version of a name is allowed")
}

func TestCreate_ARelationshipToAMissingSpecificationIsAValidationError(t *testing.T) {
	db := newDB(t)
	repo := repository.NewSpecificationRepo(db)

	err := run(t, db, func(ctx context.Context) error {
		return repo.Create(ctx, spec("x", "X", domain.TypeCFS, dep("does-not-exist")))
	})

	assert.True(t, domain.IsValidation(err), "got %v", err)
	_, getErr := repo.Get(context.Background(), "x")
	assert.ErrorIs(t, getErr, domain.ErrNotFound, "the failed create rolled back")
}

func TestGet_NotFound(t *testing.T) {
	repo := repository.NewSpecificationRepo(newDB(t))
	_, err := repo.Get(context.Background(), "nope")
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestList_FiltersPagesAndCounts(t *testing.T) {
	db := newDB(t)
	repo := repository.NewSpecificationRepo(db)
	retired := spec("a", "Alpha", domain.TypeRFS)
	retired.LifecycleStatus = domain.StatusRetired
	alpha2 := spec("a2", "Alpha", domain.TypeRFS)
	alpha2.Version = "2.0"
	mustCreate(t, db, repo, retired, alpha2, spec("z", "Zulu", domain.TypeCFS, dep("a")))
	ctx := context.Background()

	all, total, err := repo.List(ctx, ports.ListFilter{Limit: 100})
	require.NoError(t, err)
	assert.Equal(t, 6, total, "three seeds and three new")
	ids := []string{}
	for _, s := range all {
		ids = append(ids, s.ID)
	}
	assert.Equal(t, []string{"a", "a2", "RFS_CPE", "RFS_GPON", "CFS_HSI", "z"}, ids, "ordered by name, version")

	byName, total, err := repo.List(ctx, ports.ListFilter{Name: "Alpha", Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	assert.Len(t, byName, 2)

	byAll, total, err := repo.List(ctx, ports.ListFilter{Name: "Alpha", Version: "2.0", LifecycleStatus: domain.StatusActive,
		Type: domain.TypeRFS, Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 1, total)
	assert.Equal(t, "a2", byAll[0].ID)

	cfsOnly, total, err := repo.List(ctx, ports.ListFilter{Type: domain.TypeCFS, Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	for _, s := range cfsOnly {
		assert.Equal(t, domain.TypeCFS, s.Type)
	}

	page, total, err := repo.List(ctx, ports.ListFilter{Offset: 3, Limit: 2})
	require.NoError(t, err)
	assert.Equal(t, 6, total, "the count ignores the page")
	require.Len(t, page, 2)
	assert.Equal(t, "RFS_GPON", page[0].ID)
	assert.Equal(t, "CFS_HSI", page[1].ID)
	assert.Equal(t, "RFS_GPON", page[1].Relationships[0].ID, "relationships are loaded for the page")

	none, total, err := repo.List(ctx, ports.ListFilter{Name: "nothing", Limit: 10})
	require.NoError(t, err)
	assert.Zero(t, total)
	assert.Empty(t, none)
}

func TestUpdate_ReplacesEveryWritableFieldIncludingZeroValues(t *testing.T) {
	db := newDB(t)
	repo := repository.NewSpecificationRepo(db)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	original := spec("u", "Updatable", domain.TypeCFS, dep("RFS_GPON"), dep("CFS_HSI"))
	original.Description, original.IsBundle = "old", true
	original.ValidFor = domain.TimePeriod{StartDateTime: &start}
	original.Characteristics = []domain.Characteristic{{Name: "c", ValueType: "string"}}
	mustCreate(t, db, repo, original)

	changed := spec("u", "Renamed", domain.TypeCFS, domain.Relationship{ID: "RFS_GPON", RelationshipType: domain.RelSubstitution})
	changed.Version, changed.LifecycleStatus = "3.0", domain.StatusRetired
	changed.LastUpdate = original.LastUpdate.Add(time.Hour)
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.Update(ctx, changed) }))

	got, err := repo.Get(context.Background(), "u")
	require.NoError(t, err)
	assert.Equal(t, changed.Name, got.Name)
	assert.Empty(t, got.Description, "an empty value is written, not skipped")
	assert.False(t, got.IsBundle)
	assert.Nil(t, got.ValidFor.StartDateTime)
	assert.Empty(t, got.Characteristics)
	assert.Equal(t, "3.0", got.Version)
	assert.Equal(t, domain.StatusRetired, got.LifecycleStatus)
	assert.Equal(t, changed.LastUpdate, got.LastUpdate)
	assert.Equal(t, changed.Relationships, got.Relationships, "the relationship list is replaced")
}

func TestUpdate_Failures(t *testing.T) {
	db := newDB(t)
	repo := repository.NewSpecificationRepo(db)
	mustCreate(t, db, repo, spec("u", "Updatable", domain.TypeCFS))

	missing := spec("ghost", "Ghost", domain.TypeCFS)
	assert.ErrorIs(t, run(t, db, func(ctx context.Context) error { return repo.Update(ctx, missing) }), domain.ErrNotFound)

	clash := spec("u", "High Speed Internet CFS", domain.TypeCFS)
	assert.ErrorIs(t, run(t, db, func(ctx context.Context) error { return repo.Update(ctx, clash) }), domain.ErrAlreadyExists)

	dangling := spec("u", "Updatable", domain.TypeCFS, dep("does-not-exist"))
	err := run(t, db, func(ctx context.Context) error { return repo.Update(ctx, dangling) })
	assert.True(t, domain.IsValidation(err), "got %v", err)
}

func TestDelete_RemovesTheSpecificationAndItsOwnRelationships(t *testing.T) {
	db := newDB(t)
	repo := repository.NewSpecificationRepo(db)
	mustCreate(t, db, repo, spec("d", "Deletable", domain.TypeCFS, dep("RFS_GPON")))

	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.Delete(ctx, "d") }))

	_, err := repo.Get(context.Background(), "d")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	var n int64
	require.NoError(t, db.Table("service_specification_relationships").Where("source_id = ?", "d").Count(&n).Error)
	assert.Zero(t, n)
	_, err = repo.Get(context.Background(), "RFS_GPON")
	assert.NoError(t, err, "the target is untouched")
}

func TestDelete_Failures(t *testing.T) {
	db := newDB(t)
	repo := repository.NewSpecificationRepo(db)

	err := run(t, db, func(ctx context.Context) error { return repo.Delete(ctx, "RFS_GPON") })
	assert.ErrorIs(t, err, domain.ErrInUse, "CFS_HSI still depends on it")
	_, getErr := repo.Get(context.Background(), "RFS_GPON")
	assert.NoError(t, getErr)

	err = run(t, db, func(ctx context.Context) error { return repo.Delete(ctx, "ghost") })
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

// failOn makes every statement of the given kind ("query", "create", "update" or "delete") on
// table fail with boom; a "count" query is a kind of its own. It returns boom.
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
	case "update":
		_ = db.Callback().Update().Before("gorm:update").Register(name, fail)
	case "delete":
		_ = db.Callback().Delete().Before("gorm:delete").Register(name, fail)
	}
	return boom
}

const (
	specTable  = "service_specifications"
	relTable   = "service_specification_relationships"
	offerTable = "service_specification_offerings"
)

func TestRepositoryReportsStorageFailuresUnchanged(t *testing.T) {
	tests := []struct {
		name string
		kind string
		tbl  string
		call func(repo *repository.SpecificationRepo, ctx context.Context) error
	}{
		{"get specification", "query", specTable, func(r *repository.SpecificationRepo, ctx context.Context) error {
			_, err := r.Get(ctx, "CFS_HSI")
			return err
		}},
		{"get relationships", "query", relTable, func(r *repository.SpecificationRepo, ctx context.Context) error {
			_, err := r.Get(ctx, "CFS_HSI")
			return err
		}},
		{"list count", "count", specTable, func(r *repository.SpecificationRepo, ctx context.Context) error {
			_, _, err := r.List(ctx, ports.ListFilter{Limit: 5})
			return err
		}},
		{"list page", "query", specTable, func(r *repository.SpecificationRepo, ctx context.Context) error {
			_, _, err := r.List(ctx, ports.ListFilter{Limit: 5})
			return err
		}},
		{"list relationships", "query", relTable, func(r *repository.SpecificationRepo, ctx context.Context) error {
			_, _, err := r.List(ctx, ports.ListFilter{Limit: 5})
			return err
		}},
		{"create specification", "create", specTable, func(r *repository.SpecificationRepo, ctx context.Context) error {
			return r.Create(ctx, spec("n", "New", domain.TypeCFS))
		}},
		{"create relationships", "create", relTable, func(r *repository.SpecificationRepo, ctx context.Context) error {
			return r.Create(ctx, spec("n", "New", domain.TypeCFS, dep("RFS_GPON")))
		}},
		{"update specification", "update", specTable, func(r *repository.SpecificationRepo, ctx context.Context) error {
			return r.Update(ctx, spec("CFS_HSI", "High Speed Internet CFS", domain.TypeCFS))
		}},
		{"update clears relationships", "delete", relTable, func(r *repository.SpecificationRepo, ctx context.Context) error {
			return r.Update(ctx, spec("CFS_HSI", "High Speed Internet CFS", domain.TypeCFS))
		}},
		{"update inserts relationships", "create", relTable, func(r *repository.SpecificationRepo, ctx context.Context) error {
			return r.Update(ctx, spec("CFS_HSI", "High Speed Internet CFS", domain.TypeCFS, dep("RFS_GPON")))
		}},
		{"get offerings", "query", offerTable, func(r *repository.SpecificationRepo, ctx context.Context) error {
			_, err := r.Get(ctx, "CFS_HSI")
			return err
		}},
		{"list offerings", "query", offerTable, func(r *repository.SpecificationRepo, ctx context.Context) error {
			_, _, err := r.List(ctx, ports.ListFilter{Limit: 5})
			return err
		}},
		{"create offerings", "create", offerTable, func(r *repository.SpecificationRepo, ctx context.Context) error {
			n := spec("n", "New", domain.TypeCFS)
			n.ProductOfferings = []string{"PO_N"}
			return r.Create(ctx, n)
		}},
		{"update clears offerings", "delete", offerTable, func(r *repository.SpecificationRepo, ctx context.Context) error {
			return r.Update(ctx, spec("CFS_HSI", "High Speed Internet CFS", domain.TypeCFS))
		}},
		{"delete", "delete", specTable, func(r *repository.SpecificationRepo, ctx context.Context) error {
			return r.Delete(ctx, "CFS_HSI")
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db := newDB(t)
			boom := failOn(db, tc.kind, tc.tbl)
			repo := repository.NewSpecificationRepo(db)

			err := run(t, db, func(ctx context.Context) error { return tc.call(repo, ctx) })

			assert.ErrorIs(t, err, boom)
		})
	}
}
