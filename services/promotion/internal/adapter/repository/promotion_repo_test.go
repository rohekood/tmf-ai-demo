package repository_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/source"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/promotion/internal/adapter/repository"
	"tmf/services/promotion/internal/core/domain"
	"tmf/services/promotion/internal/core/ports"
)

const (
	offeringA = "5b7e0d0a-0000-4000-8000-000000000001"
	offeringB = "5b7e0d0a-0000-4000-8000-000000000002"
)

// run executes fn under TransactionManager.Run, the only way a write reaches the repository.
func run(t *testing.T, db *gorm.DB, fn func(ctx context.Context) error) error {
	t.Helper()
	return repository.NewTransactionManager(db).Run(context.Background(), fn)
}

func promo(id, name, status string, created time.Time) *domain.Promotion {
	return &domain.Promotion{
		ID: id, Name: name, PromotionType: domain.TypeDiscount, LifecycleStatus: status,
		LastUpdate: created,
		Patterns: []domain.Pattern{{Actions: []domain.Action{
			{Type: domain.ActionPercentage, Value: "15", OfferingID: offeringA}}}},
	}
}

func mustCreate(t *testing.T, db *gorm.DB, repo *repository.PromotionRepo, ps ...*domain.Promotion) {
	t.Helper()
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		for _, p := range ps {
			if err := repo.Create(ctx, p); err != nil {
				return err
			}
		}
		return nil
	}))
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
	require.NoError(t, db.Exec("CREATE TABLE promotions (id int)").Error)
	assert.ErrorContains(t, repository.Migrate(url), "failed to run migrations")
}

func TestCreateAndGet_RoundTripEveryField(t *testing.T) {
	db := newDB(t)
	repo := repository.NewPromotionRepo(db)
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)
	prio := 4
	want := &domain.Promotion{
		ID: "11111111-1111-4111-8111-111111111111", Name: "Winter 15", Description: "15 % off", PromotionType: domain.TypeDiscount,
		LifecycleStatus: domain.StatusRelease, ValidFor: domain.TimePeriod{StartDateTime: &start, EndDateTime: &end},
		LastUpdate: time.Date(2027, 1, 1, 9, 30, 0, 123456000, time.UTC),
		Patterns: []domain.Pattern{{Name: "winter-15", Description: "p", Priority: &prio, Actions: []domain.Action{
			{Type: domain.ActionPercentage, Value: "15.5", OfferingID: offeringA},
			{Type: domain.ActionPercentage, Value: "15.5", OfferingID: offeringB}}}},
	}

	mustCreate(t, db, repo, want)
	got, err := repo.Get(context.Background(), want.ID)

	require.NoError(t, err)
	assert.Equal(t, want, got, "actions come back in the order they were written, microseconds intact")
}

func TestCreateAndGet_AnEveryOfferingActionAndOpenBounds(t *testing.T) {
	db := newDB(t)
	repo := repository.NewPromotionRepo(db)
	p := promo("all", "All", domain.StatusDraft, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	p.Patterns[0].Actions = []domain.Action{{Type: domain.ActionPercentage, Value: "10"}}
	mustCreate(t, db, repo, p)

	got, err := repo.Get(context.Background(), "all")

	require.NoError(t, err)
	assert.Equal(t, p, got)
	assert.Nil(t, got.ValidFor.StartDateTime)
	assert.Nil(t, got.Patterns[0].Priority)
	assert.Empty(t, got.Patterns[0].Actions[0].OfferingID)
}

func TestGet_UnknownIsNotFound(t *testing.T) {
	repo := repository.NewPromotionRepo(newDB(t))
	_, err := repo.Get(context.Background(), "missing")
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestGet_ReportsADatabaseFailure(t *testing.T) {
	db := newDB(t)
	repo := repository.NewPromotionRepo(db)
	require.NoError(t, db.Exec("DROP TABLE promotion_actions").Error)
	mustCreateRow(t, db)
	_, err := repo.Get(context.Background(), "x")
	require.Error(t, err)
	assert.NotErrorIs(t, err, domain.ErrNotFound)

	require.NoError(t, db.Exec("DROP TABLE promotion_patterns CASCADE").Error)
	_, err = repo.Get(context.Background(), "x")
	require.Error(t, err)

	require.NoError(t, db.Exec("DROP TABLE promotions CASCADE").Error)
	_, err = repo.Get(context.Background(), "x")
	require.Error(t, err)
	assert.NotErrorIs(t, err, domain.ErrNotFound)
}

// mustCreateRow inserts a promotion row with raw SQL, for tests that then break the child tables.
func mustCreateRow(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Exec(`INSERT INTO promotions (id, name, promotion_type, lifecycle_status, last_update)
		VALUES ('x', 'X', 'Discount', 'draft', now())`).Error)
}

func TestGetForUpdate_LocksTheRowUntilTheTransactionEnds(t *testing.T) {
	db := newDB(t)
	repo := repository.NewPromotionRepo(db)
	mustCreate(t, db, repo, promo("p", "P", domain.StatusDraft, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)))

	// Without a transaction there is nothing to hold the lock.
	_, err := repo.GetForUpdate(context.Background(), "p")
	assert.ErrorIs(t, err, repository.ErrNoTransaction)

	locked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- run(t, db, func(ctx context.Context) error {
			if _, err := repo.GetForUpdate(ctx, "p"); err != nil {
				return err
			}
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked
	// A second locker must wait: NOWAIT on the same row fails while the first holds it.
	err = run(t, db, func(ctx context.Context) error {
		tx, _ := repository.WriteTx(ctx)
		return tx.Exec("SELECT 1 FROM promotions WHERE id = 'p' FOR UPDATE NOWAIT").Error
	})
	assert.Error(t, err, "the row is locked by the first transaction")
	close(release)
	require.NoError(t, <-done)

	require.NoError(t, run(t, db, func(ctx context.Context) error {
		_, err := repo.GetForUpdate(ctx, "p")
		return err
	}))
	err = run(t, db, func(ctx context.Context) error {
		_, err := repo.GetForUpdate(ctx, "missing")
		return err
	})
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestList_FiltersPagesAndCounts(t *testing.T) {
	db := newDB(t)
	repo := repository.NewPromotionRepo(db)
	base := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	// created_at is the database's now(): the list order is newest first, ties by id.
	for i, s := range []string{domain.StatusRelease, domain.StatusDraft, domain.StatusRelease, domain.StatusSuspend} {
		mustCreate(t, db, repo, promo("p"+string(rune('0'+i)), "Promo "+s, s, base))
	}

	all, total, err := repo.List(context.Background(), ports.ListFilter{Limit: 100})
	require.NoError(t, err)
	assert.Equal(t, 4, total)
	require.Len(t, all, 4)
	for _, p := range all {
		require.Len(t, p.Patterns, 1, "the children come with the page")
		require.Len(t, p.Patterns[0].Actions, 1)
	}
	assert.Equal(t, []string{"p3", "p2", "p1", "p0"}, []string{all[0].ID, all[1].ID, all[2].ID, all[3].ID}, "newest first")

	released, total, err := repo.List(context.Background(), ports.ListFilter{LifecycleStatus: domain.StatusRelease, Limit: 100})
	require.NoError(t, err)
	assert.Equal(t, 2, total)
	require.Len(t, released, 2)
	assert.Equal(t, domain.StatusRelease, released[0].LifecycleStatus)

	page, total, err := repo.List(context.Background(), ports.ListFilter{Offset: 1, Limit: 2})
	require.NoError(t, err)
	assert.Equal(t, 4, total, "the total ignores paging")
	assert.Len(t, page, 2)

	none, total, err := repo.List(context.Background(), ports.ListFilter{LifecycleStatus: domain.StatusRetirement, Limit: 10})
	require.NoError(t, err)
	assert.Zero(t, total)
	assert.Empty(t, none)
}

func TestList_ReportsDatabaseFailures(t *testing.T) {
	for _, drop := range [][]string{{"promotion_actions"}, {"promotion_actions", "promotion_patterns"}, {"promotion_actions", "promotion_patterns", "promotions"}} {
		db := newDB(t)
		repo := repository.NewPromotionRepo(db)
		mustCreate(t, db, repo, promo("p", "P", domain.StatusDraft, time.Now()))
		for _, table := range drop {
			require.NoError(t, db.Exec("DROP TABLE "+table+" CASCADE").Error)
		}
		_, _, err := repo.List(context.Background(), ports.ListFilter{Limit: 10})
		assert.Error(t, err, drop)
	}
	// The listing itself fails when the page query does (an invalid column after the count).
	db := newDB(t)
	repo := repository.NewPromotionRepo(db)
	require.NoError(t, db.Exec("DROP TABLE promotions CASCADE").Error)
	_, _, err := repo.List(context.Background(), ports.ListFilter{Limit: 10})
	assert.Error(t, err)
}

func TestList_ReportsAFailureOfThePageQueryAfterTheCount(t *testing.T) {
	db := newDB(t)
	repo := repository.NewPromotionRepo(db)
	boom := errors.New("page query refused")
	// The count succeeds; the query that pages (ORDER BY created_at) fails.
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("fail-page", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "ORDER BY created_at") {
			_ = tx.AddError(boom)
		}
	}))
	_, _, err := repo.List(context.Background(), ports.ListFilter{Limit: 10})
	assert.ErrorIs(t, err, boom)
}

func TestCreateAndGet_SeveralPatternsKeepTheirOwnActions(t *testing.T) {
	db := newDB(t)
	repo := repository.NewPromotionRepo(db)
	p := promo("two", "Two", domain.StatusDraft, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	p.Patterns = append(p.Patterns, domain.Pattern{Name: "second", Actions: []domain.Action{
		{Type: domain.ActionPercentage, Value: "5"}, {Type: domain.ActionPercentage, Value: "5", OfferingID: offeringB}}})
	mustCreate(t, db, repo, p)

	got, err := repo.Get(context.Background(), "two")

	require.NoError(t, err, "the schema keeps the list shape of TMF671 even though the domain allows one pattern")
	assert.Equal(t, p, got)
}

func TestUpdate_ReplacesTheFieldsThePatternAndTheActions(t *testing.T) {
	db := newDB(t)
	repo := repository.NewPromotionRepo(db)
	mustCreate(t, db, repo, promo("p", "Before", domain.StatusDraft, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)))
	start := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	after := promo("p", "After", domain.StatusRelease, time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC))
	after.Description = "now described"
	after.ValidFor = domain.TimePeriod{StartDateTime: &start}
	after.Patterns[0].Actions = []domain.Action{
		{Type: domain.ActionPercentage, Value: "20", OfferingID: offeringB},
		{Type: domain.ActionPercentage, Value: "20", OfferingID: offeringA}}

	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.Update(ctx, after) }))
	got, err := repo.Get(context.Background(), "p")
	require.NoError(t, err)
	assert.Equal(t, after, got)

	// Clearing the bounds writes NULL back.
	after.ValidFor = domain.TimePeriod{}
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.Update(ctx, after) }))
	got, err = repo.Get(context.Background(), "p")
	require.NoError(t, err)
	assert.Nil(t, got.ValidFor.StartDateTime)

	var patterns, actions int64
	require.NoError(t, db.Table("promotion_patterns").Count(&patterns).Error)
	require.NoError(t, db.Table("promotion_actions").Count(&actions).Error)
	assert.EqualValues(t, 1, patterns)
	assert.EqualValues(t, 2, actions, "the old actions are gone")
}

func TestUpdate_Failures(t *testing.T) {
	db := newDB(t)
	repo := repository.NewPromotionRepo(db)
	err := run(t, db, func(ctx context.Context) error {
		return repo.Update(ctx, promo("missing", "M", domain.StatusDraft, time.Now()))
	})
	assert.ErrorIs(t, err, domain.ErrNotFound)

	mustCreate(t, db, repo, promo("p", "P", domain.StatusDraft, time.Now()))
	bad := promo("p", "P", "Active", time.Now())
	err = run(t, db, func(ctx context.Context) error { return repo.Update(ctx, bad) })
	require.Error(t, err, "the database refuses a status outside the six")
	assert.NotErrorIs(t, err, domain.ErrNotFound)

	// The children fail after the row was updated: the transaction rolls all of it back.
	broken := promo("p", "Renamed", domain.StatusRelease, time.Now())
	broken.Patterns[0].Actions[0].Type = "voucher"
	err = run(t, db, func(ctx context.Context) error { return repo.Update(ctx, broken) })
	require.Error(t, err)
	got, getErr := repo.Get(context.Background(), "p")
	require.NoError(t, getErr)
	assert.Equal(t, "P", got.Name)
	assert.Len(t, got.Patterns[0].Actions, 1)
}

func TestCreate_Failures(t *testing.T) {
	db := newDB(t)
	repo := repository.NewPromotionRepo(db)
	mustCreate(t, db, repo, promo("p", "P", domain.StatusDraft, time.Now()))

	err := run(t, db, func(ctx context.Context) error {
		return repo.Create(ctx, promo("p", "Again", domain.StatusDraft, time.Now()))
	})
	assert.Error(t, err, "a duplicate id")

	bad := promo("q", "Q", domain.StatusDraft, time.Now())
	bad.Patterns[0].Actions[0].Type = "voucher"
	err = run(t, db, func(ctx context.Context) error { return repo.Create(ctx, bad) })
	assert.Error(t, err, "the action type check")
	_, getErr := repo.Get(context.Background(), "q")
	assert.ErrorIs(t, getErr, domain.ErrNotFound, "rolled back as a whole")

	// A failing pattern insert: the type 'Award' breaks the promotions check first, so break the pattern differently.
	noPattern := promo("r", "R", domain.StatusDraft, time.Now())
	noPattern.Patterns = nil
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.Create(ctx, noPattern) }), "the repository stores what it is given; the domain requires a pattern")
	got, err := repo.Get(context.Background(), "r")
	require.NoError(t, err)
	assert.Empty(t, got.Patterns)

	require.NoError(t, db.Exec("DROP TABLE promotion_actions CASCADE").Error)
	err = run(t, db, func(ctx context.Context) error {
		return repo.Create(ctx, promo("s", "S", domain.StatusDraft, time.Now()))
	})
	assert.Error(t, err, "the actions insert fails")
	require.NoError(t, db.Exec("DROP TABLE promotion_patterns CASCADE").Error)
	err = run(t, db, func(ctx context.Context) error {
		return repo.Create(ctx, promo("t", "T", domain.StatusDraft, time.Now()))
	})
	assert.Error(t, err, "the pattern insert fails")
}

func TestDelete_RemovesThePromotionWithItsChildrenOrIsNotFound(t *testing.T) {
	db := newDB(t)
	repo := repository.NewPromotionRepo(db)
	mustCreate(t, db, repo, promo("p", "P", domain.StatusDraft, time.Now()), promo("q", "Q", domain.StatusDraft, time.Now()))

	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.Delete(ctx, "p") }))

	_, err := repo.Get(context.Background(), "p")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	var patterns, actions int64
	require.NoError(t, db.Table("promotion_patterns").Count(&patterns).Error)
	require.NoError(t, db.Table("promotion_actions").Count(&actions).Error)
	assert.EqualValues(t, 1, patterns, "q keeps its own")
	assert.EqualValues(t, 1, actions)

	err = run(t, db, func(ctx context.Context) error { return repo.Delete(ctx, "p") })
	assert.ErrorIs(t, err, domain.ErrNotFound)

	require.NoError(t, db.Exec("DROP TABLE promotion_actions CASCADE; DROP TABLE promotion_patterns CASCADE; DROP TABLE promotions CASCADE").Error)
	err = run(t, db, func(ctx context.Context) error { return repo.Delete(ctx, "q") })
	assert.Error(t, err)
	assert.NotErrorIs(t, err, domain.ErrNotFound)
}

func TestUpdate_ReportsADatabaseFailureOfTheRowAndOfTheChildren(t *testing.T) {
	db := newDB(t)
	repo := repository.NewPromotionRepo(db)
	mustCreate(t, db, repo, promo("p", "P", domain.StatusDraft, time.Now()))
	require.NoError(t, db.Exec("ALTER TABLE promotion_patterns RENAME TO gone").Error)
	err := run(t, db, func(ctx context.Context) error {
		return repo.Update(ctx, promo("p", "P2", domain.StatusDraft, time.Now()))
	})
	assert.Error(t, err, "deleting the old pattern fails")

	require.NoError(t, db.Exec("DROP TABLE promotions CASCADE").Error)
	err = run(t, db, func(ctx context.Context) error {
		return repo.Update(ctx, promo("p", "P2", domain.StatusDraft, time.Now()))
	})
	assert.Error(t, err)
	assert.NotErrorIs(t, err, domain.ErrNotFound)
}
