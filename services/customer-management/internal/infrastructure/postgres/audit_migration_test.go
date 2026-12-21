package postgres

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func auditedTables(t *testing.T, db *gorm.DB) []string {
	t.Helper()
	var tables []string
	require.NoError(t, db.Raw(`SELECT DISTINCT event_object_table FROM information_schema.triggers
		WHERE trigger_schema = 'public' AND trigger_name = 'audit_trigger' ORDER BY 1`).Scan(&tables).Error)
	return tables
}

// TestAuditMigration_UpDownUp runs the audit migration (000011) up, down, up (and up again, to
// prove it is idempotent) on a fresh database.
func TestAuditMigration_UpDownUp(t *testing.T) {
	ctx := context.Background()
	pg, err := tcpostgres.Run(ctx, "postgres:15",
		tcpostgres.WithDatabase("migdb"), tcpostgres.WithUsername("postgres"), tcpostgres.WithPassword("password"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(60*time.Second)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Terminate(ctx) })

	connStr, err := pg.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	_, file, _, _ := runtime.Caller(0)
	mig, err := migrate.New("file://"+filepath.Join(filepath.Dir(file), "migrations"), connStr)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = mig.Close() })
	db, err := gorm.Open(gormPostgres.Open(connStr), &gorm.Config{})
	require.NoError(t, err)

	require.NoError(t, mig.Migrate(10))
	before := auditedTables(t, db)
	for _, table := range auditedChildTables {
		assert.NotContains(t, before, table)
	}

	require.NoError(t, mig.Steps(1)) // up to 000011
	after := auditedTables(t, db)
	assert.Subset(t, after, auditedChildTables)
	assert.NotContains(t, after, "outbox_events")

	require.NoError(t, mig.Steps(-1)) // down 000011
	assert.Equal(t, before, auditedTables(t, db))

	require.NoError(t, mig.Steps(1)) // up again
	assert.Equal(t, after, auditedTables(t, db))

	// Idempotent: re-running the up script over an audited schema must not fail or duplicate.
	up, err := migrationSQL("000011_audit_remaining_tables.up.sql")
	require.NoError(t, err)
	require.NoError(t, db.Exec(up).Error)
	assert.Equal(t, after, auditedTables(t, db))
}

func migrationSQL(name string) (string, error) {
	_, file, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(file), "migrations", name))
	return string(b), err
}
