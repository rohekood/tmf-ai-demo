package repository_test

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/product-configurator/internal/adapter/repository"
	"tmf/services/product-configurator/internal/core/domain"
)

const migrationsDir = "file://../../infrastructure/postgres/migrations"

func openGorm(t *testing.T, url string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

// freshDB creates an empty database next to the shared one and returns its URL.
func freshDB(t *testing.T, name string) string {
	t.Helper()
	base := strings.TrimSpace(dbURL)
	admin := openGorm(t, base)
	require.NoError(t, admin.Exec("DROP DATABASE IF EXISTS "+name+" WITH (FORCE)").Error)
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	t.Cleanup(func() { _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error })
	u, err := url.Parse(base)
	require.NoError(t, err)
	u.Path = "/" + name
	return u.String()
}

// setup migrates a database of its own and returns a handle on it, so tests never see each
// other's rows (the migration seeds the demo policies in every one).
func setup(t *testing.T, name string) *gorm.DB {
	t.Helper()
	url := freshDB(t, name)
	m, err := migrate.New(migrationsDir, url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Up())
	return openGorm(t, url)
}

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func newPolicy(id, name, status string) domain.Policy {
	return domain.Policy{
		ID: id, Name: name, Description: "d", Status: status, Version: 1, CreatedAt: t0, UpdatedAt: t0,
		Rules: []domain.Rule{
			{Type: domain.RuleRequires, Subject: domain.Selector{Offering: "A"}, Target: domain.Selector{Category: "C"}, Message: "m"},
			{Type: domain.RuleMaxQuantity, Subject: domain.Selector{Category: "Devices"}, Max: 3},
		},
	}
}

func TestCreateAndGetRoundTripARule(t *testing.T) {
	db := setup(t, "cfg_roundtrip")
	repo := repository.NewRepository(db)
	p := newPolicy("p-1", "Zeta", domain.StatusActive)
	require.NoError(t, repo.Create(context.Background(), p))

	got, err := repo.Get(context.Background(), "p-1")
	require.NoError(t, err)
	assert.Equal(t, p, got)

	require.Error(t, repo.Create(context.Background(), p), "a duplicate id is refused")
}

func TestGetUnknownIsNotFound(t *testing.T) {
	repo := repository.NewRepository(setup(t, "cfg_get_unknown"))
	_, err := repo.Get(context.Background(), "nope")
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestListFiltersOrdersAndPages(t *testing.T) {
	db := setup(t, "cfg_list")
	require.NoError(t, db.Exec("DELETE FROM policies").Error)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	for _, p := range []domain.Policy{
		newPolicy("b", "Same", domain.StatusActive), newPolicy("a", "Same", domain.StatusInactive),
		newPolicy("c", "Alpha", domain.StatusInactive), newPolicy("d", "Omega", domain.StatusActive),
	} {
		require.NoError(t, repo.Create(ctx, p))
	}
	ids := func(ps []domain.Policy, err error) []string {
		require.NoError(t, err)
		var out []string
		for _, p := range ps {
			out = append(out, p.ID)
		}
		return out
	}
	assert.Equal(t, []string{"c", "d", "a", "b"}, ids(repo.List(ctx, "", 0, 10)), "by name, then id")
	assert.Equal(t, []string{"d", "b"}, ids(repo.List(ctx, domain.StatusActive, 0, 10)))
	assert.Equal(t, []string{"c", "a"}, ids(repo.List(ctx, domain.StatusInactive, 0, 10)))
	assert.Equal(t, []string{"d", "a"}, ids(repo.List(ctx, "", 1, 2)), "offset and limit")
	assert.Equal(t, []string{"d", "b"}, ids(repo.ListActive(ctx)))
}

func TestUpdateAndDelete(t *testing.T) {
	db := setup(t, "cfg_update_delete")
	repo := repository.NewRepository(db)
	ctx := context.Background()
	p := newPolicy("p-1", "A", domain.StatusActive)
	require.NoError(t, repo.Create(ctx, p))

	p.Name, p.Description, p.Status, p.Version = "B", "", domain.StatusInactive, 2
	p.UpdatedAt = t0.Add(time.Hour)
	p.Rules = []domain.Rule{{Type: domain.RuleExcludes, Subject: domain.Selector{Offering: "X"}, Target: domain.Selector{Offering: "Y"}}}
	require.NoError(t, repo.Update(ctx, p))
	got, err := repo.Get(ctx, "p-1")
	require.NoError(t, err)
	assert.Equal(t, p, got)

	missing := newPolicy("gone", "G", domain.StatusActive)
	assert.ErrorIs(t, repo.Update(ctx, missing), domain.ErrNotFound)

	require.NoError(t, repo.Delete(ctx, "p-1"))
	_, err = repo.Get(ctx, "p-1")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	assert.ErrorIs(t, repo.Delete(ctx, "p-1"), domain.ErrNotFound)
}

var errInjected = errors.New("injected db failure")

// failWhen makes every statement of the kind that touches needle fail, on this handle only.
func failWhen(t *testing.T, db *gorm.DB, kind, needle string) {
	t.Helper()
	fn := func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), needle) || tx.Statement.Table == needle {
			_ = tx.AddError(errInjected)
		}
	}
	var err error
	switch kind {
	case "create":
		err = db.Callback().Create().Before("gorm:create").Register("fail:create:"+needle, fn)
	case "query":
		err = db.Callback().Query().Before("gorm:query").Register("fail:query:"+needle, fn)
	case "update":
		err = db.Callback().Update().Before("gorm:update").Register("fail:update:"+needle, fn)
	case "raw":
		err = db.Callback().Raw().Before("gorm:raw").Register("fail:raw:"+needle, fn)
	case "delete":
		err = db.Callback().Delete().Before("gorm:delete").Register("fail:delete:"+needle, fn)
	default:
		t.Fatalf("unknown kind %q", kind)
	}
	require.NoError(t, err)
}

func TestDatabaseFailuresAreReported(t *testing.T) {
	ctx := context.Background()
	p := newPolicy("p-1", "A", domain.StatusActive)
	db := setup(t, "cfg_failures")
	repo := repository.NewRepository(db)
	require.NoError(t, repo.Create(ctx, p))

	failWhen(t, db, "create", "policies")
	assert.ErrorIs(t, repo.Create(ctx, newPolicy("p-2", "B", domain.StatusActive)), errInjected)
	failWhen(t, db, "update", "policies")
	assert.ErrorIs(t, repo.Update(ctx, p), errInjected)
	failWhen(t, db, "delete", "policies")
	assert.ErrorIs(t, repo.Delete(ctx, "p-1"), errInjected)
	failWhen(t, db, "query", "policies")
	_, err := repo.Get(ctx, "p-1")
	assert.ErrorIs(t, err, errInjected)
	_, err = repo.List(ctx, "", 0, 10)
	assert.ErrorIs(t, err, errInjected)
	_, err = repo.ListActive(ctx)
	assert.ErrorIs(t, err, errInjected)
}

func TestACorruptStoredRuleIsAnErrorNotASkippedRule(t *testing.T) {
	db := setup(t, "cfg_corrupt")
	repo := repository.NewRepository(db)
	// The column is jsonb, so "rules" can hold valid JSON of the wrong shape.
	require.NoError(t, db.Exec(`INSERT INTO policies (id, name, lifecycle_status, rules) VALUES ('bad', 'Bad', 'Active', '{"not":"an array"}')`).Error)
	ctx := context.Background()
	_, err := repo.Get(ctx, "bad")
	require.ErrorContains(t, err, "decode rules of policy bad")
	_, err = repo.List(ctx, "", 0, 100)
	require.ErrorContains(t, err, "decode rules of policy bad")
	_, err = repo.ListActive(ctx)
	require.ErrorContains(t, err, "decode rules of policy bad")
}

// Writes are audited as the user the context carries, else the service's system user.
func TestWritesAreAuditedWithTheContextUser(t *testing.T) {
	db := setup(t, "cfg_audit")
	repo := repository.NewRepository(db)
	p := newPolicy("p-1", "A", domain.StatusActive)

	require.NoError(t, repo.Create(userCtx("alice"), p))
	require.NoError(t, repo.Create(context.Background(), newPolicy("p-2", "B", domain.StatusActive)))
	require.NoError(t, repo.Delete(userCtx("bob"), "p-1"))

	type row struct{ Action, User string }
	var rows []row
	require.NoError(t, db.Raw(`SELECT action, user_name AS "user" FROM audit.logged_actions
	  WHERE table_name = 'policies' AND (new_data->>'id' IN ('p-1','p-2') OR original_data->>'id' = 'p-1') ORDER BY action_tstamp_clk`).Scan(&rows).Error)
	assert.Equal(t, []row{{"I", "alice"}, {"I", "system.product-configurator"}, {"D", "bob"}}, rows)
}

func userCtx(user string) context.Context {
	return context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, user)
}

// A write whose audit user cannot be set fails and writes nothing: no row is ever audited as
// the database login.
func TestAWriteWhoseAuditUserCannotBeSetIsRefused(t *testing.T) {
	db := setup(t, "cfg_audit_fail")
	repo := repository.NewRepository(db)
	failWhen(t, db, "raw", "set_config")
	err := repo.Create(context.Background(), newPolicy("p-1", "A", domain.StatusActive))
	require.ErrorIs(t, err, errInjected)
	var n int
	require.NoError(t, db.Raw(`SELECT count(*) FROM policies WHERE id = 'p-1'`).Scan(&n).Error)
	assert.Zero(t, n)
}
