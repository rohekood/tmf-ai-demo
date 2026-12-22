package repository_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
)

// openAuditedDB returns a pooled connection to a database built by the real migrations (audit
// schema and triggers included), with several connections allowed so a test can tell a
// transaction-local setting from a session one.
func openAuditedDB(t *testing.T, name string) *gorm.DB {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, sharedDB.Exec("CREATE DATABASE "+name).Error)
	t.Cleanup(func() { _ = sharedDB.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error })
	base, err := pgContainer.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	url := strings.Replace(base, "/testdb", "/"+name, 1)

	dir, err := filepath.Abs("migrations")
	require.NoError(t, err)
	_, err = os.Stat(dir)
	require.NoError(t, err)
	m, err := migrate.New("file://"+dir, url)
	require.NoError(t, err)
	require.NoError(t, m.Up())
	_, _ = m.Close()

	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{TranslateError: true})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(5)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func auditUsers(t *testing.T, db *gorm.DB, table, action string) []string {
	t.Helper()
	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions
		WHERE table_name = ? AND action = ? ORDER BY action_tstamp_clk`, table, action).Scan(&users).Error)
	return users
}

func newCatalog(name string) *domain.Catalog {
	return &domain.Catalog{ID: uuid.New().String(), Name: name, LastUpdate: time.Now().UTC(), LifecycleStatus: "Active"}
}

// GAP-016: the acting user reaches audit.logged_actions for an insert, an update and a delete,
// because Run sets app.current_user on the very transaction that writes.
func TestTransactionManager_Run_AuditsTheActingUser(t *testing.T) {
	db := openAuditedDB(t, "auditcatalog")
	repo := repository.NewCatalogRepo(db)
	tm := repository.NewTransactionManager(db)
	alice := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	bob := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "bob")
	cat := newCatalog("c1")

	require.NoError(t, tm.Run(alice, func(ctx context.Context) error { return repo.Create(ctx, cat) }))
	cat.Name = "c1b"
	require.NoError(t, tm.Run(bob, func(ctx context.Context) error { return repo.Update(ctx, cat) }))
	require.NoError(t, tm.Run(alice, func(ctx context.Context) error { return repo.Delete(ctx, cat.ID) }))

	assert.Equal(t, []string{"alice"}, auditUsers(t, db, "catalogs", "I"))
	assert.Equal(t, []string{"bob"}, auditUsers(t, db, "catalogs", "U"))
	assert.Equal(t, []string{"alice"}, auditUsers(t, db, "catalogs", "D"))
}

// A message that carries no user is attributed to the service's system user.
func TestTransactionManager_Run_NoUserAuditsSystemUser(t *testing.T) {
	db := openAuditedDB(t, "auditcatalogsys")
	tm := repository.NewTransactionManager(db)
	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error {
		return repository.NewCatalogRepo(db).Create(ctx, newCatalog("c"))
	}))
	assert.Equal(t, []string{"system.product-catalog-management"}, auditUsers(t, db, "catalogs", "I"))
}

// set_config(..., true) is transaction-local: the user is visible to writes on the same
// transaction and does not leak to the next use of the pooled connection.
func TestTransactionManager_Run_UserDoesNotLeakAcrossPooledConnections(t *testing.T) {
	db := openAuditedDB(t, "auditcatalogleak")
	tm := repository.NewTransactionManager(db)
	alice := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	require.NoError(t, tm.Run(alice, func(ctx context.Context) error {
		return repository.NewCatalogRepo(db).Create(ctx, newCatalog("inside"))
	}))
	// A write on the bare connection (what a repository write outside Run would be, were it
	// allowed) has no user set, so the trigger falls back to the DB role.
	require.NoError(t, db.Create(repository.FromDomainCatalog(newCatalog("outside"))).Error)

	assert.Equal(t, []string{"alice", "postgres"}, auditUsers(t, db, "catalogs", "I"))
}

func TestSetAuditUser_FailsOnAClosedTransaction(t *testing.T) {
	db := openAuditedDB(t, "auditcatalogerr")
	tx := db.Begin()
	require.NoError(t, tx.Error)
	require.NoError(t, tx.Rollback().Error)
	assert.Error(t, repository.SetAuditUser(tx, "x"))
}

func TestTransactionManager_Run_FailsWhenTheUserCannotBeSet(t *testing.T) {
	db := openAuditedDB(t, "auditcatalogerr2")
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	// A set_config that raises, found before pg_catalog's on the search_path.
	require.NoError(t, db.Exec(`CREATE FUNCTION public.set_config(text, text, boolean) RETURNS text
		LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'no audit user'; END $$`).Error)
	require.NoError(t, db.Exec(`SET search_path = public, pg_catalog`).Error)

	called := false
	err = repository.NewTransactionManager(db).Run(context.Background(), func(context.Context) error { called = true; return nil })
	assert.Error(t, err)
	assert.False(t, called)
}
