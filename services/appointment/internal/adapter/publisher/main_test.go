package publisher_test

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	pgContainer "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/services/appointment/internal/adapter/repository"
	"tmf/services/appointment/internal/adapter/workforce/standin"
)

// adminURL is the test Postgres, set by TestMain; every test gets a database of its own on it.
var adminURL string

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	ctx := context.Background()
	pg, err := pgContainer.Run(ctx, "postgres:15",
		pgContainer.WithDatabase("admin_db"),
		pgContainer.WithUsername("postgres"),
		pgContainer.WithPassword("password"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(60*time.Second)),
	)
	// Terminate even when Run fails: it may still hand back the started container.
	defer func() {
		if pg != nil {
			_ = pg.Terminate(ctx)
		}
	}()
	if err != nil {
		log.Printf("failed to start postgres: %v", err)
		return 1
	}
	if adminURL, err = pg.ConnectionString(ctx, "sslmode=disable"); err != nil {
		log.Printf("failed to get the postgres connection string: %v", err)
		return 1
	}
	return m.Run()
}

var dbCounter atomic.Int64

// newDB returns a migrated database of the test's own, opened the way production does.
func newDB(t *testing.T) *gorm.DB {
	t.Helper()
	name := fmt.Sprintf("publisher_%d_%d", dbCounter.Add(1), time.Now().UnixNano())
	admin, err := gorm.Open(gormPostgres.Open(adminURL), &gorm.Config{})
	require.NoError(t, err)
	adminSQL, err := admin.DB()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error
		_ = adminSQL.Close()
	})
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	url := strings.Replace(adminURL, "/admin_db?", "/"+name+"?", 1)
	require.NoError(t, repository.Migrate(url))
	db, err := gorm.Open(gormPostgres.Open(url), repository.GormConfig())
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	seedCrew(t, db)
	return db
}

// seedCrew creates the fixture crew (TECH-001 and TECH-002, working Monday to Friday 08:00 to
// 16:00 UTC everywhere): the migrations no longer seed technicians.
func seedCrew(t *testing.T, db *gorm.DB) {
	t.Helper()
	repo := repository.NewRepo(db)
	for _, tech := range standin.DefaultCrew() {
		require.NoError(t, repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
			return repo.CreateTechnician(ctx, &tech)
		}))
	}
}

// slotStarted moves the clock of the use cases (they read now) to the start of the slot booked at
// tue, for the rest of the test: a visit cannot start or end before its slot starts.
func slotStarted(t *testing.T) {
	t.Helper()
	before := now
	now = tue
	t.Cleanup(func() { now = before })
}
