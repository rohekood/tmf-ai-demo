package postgres

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

// startPG starts a throwaway PostgreSQL and returns its postgres:// URL, or
// skips the test when no container runtime is available.
func startPG(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	defer func() {
		if r := recover(); r != nil {
			t.Skipf("Skipping integration test (testcontainers panic): %v", r)
		}
	}()
	c, err := tcpostgres.Run(ctx, "postgres:15",
		tcpostgres.WithDatabase("testdb"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(30*time.Second)),
	)
	if err != nil {
		t.Skipf("Skipping integration test (cannot start postgres): %v", err)
	}
	t.Cleanup(func() { _ = c.Terminate(ctx) })
	url, err := c.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Skipf("Skipping integration test (cannot get connection string): %v", err)
	}
	return url
}

func openDB(t *testing.T, url string) *sql.DB {
	t.Helper()
	db, err := sql.Open("postgres", url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func scalar(t *testing.T, db *sql.DB, q string, args ...any) string {
	t.Helper()
	var s sql.NullString
	if err := db.QueryRow(q, args...).Scan(&s); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return s.String
}

// assertFullSchema checks everything the migrations must leave behind.
func assertFullSchema(t *testing.T, db *sql.DB) {
	t.Helper()
	if v := scalar(t, db, "SELECT version::text || '/' || dirty::text FROM schema_migrations"); v != "4/false" {
		t.Errorf("schema_migrations = %s, want 4/false", v)
	}
	for _, tbl := range []string{"saga_instances", "saga_aliases", "outbox_events"} {
		if scalar(t, db, "SELECT to_regclass($1)::text", "public."+tbl) == "" {
			t.Errorf("table %s missing", tbl)
		}
	}
	if scalar(t, db, "SELECT to_regclass('audit.logged_actions')::text") == "" {
		t.Error("audit.logged_actions missing")
	}
	if n := scalar(t, db, "SELECT count(*)::text FROM pg_trigger WHERE tgname = 'audit_trigger_saga' AND NOT tgisinternal"); n != "1" {
		t.Errorf("audit trigger count = %s, want 1", n)
	}
	if scalar(t, db, "SELECT indexname FROM pg_indexes WHERE indexname = 'uq_saga_instances_active_cart'") == "" {
		t.Error("partial unique index uq_saga_instances_active_cart missing")
	}
	if n := scalar(t, db, "SELECT count(*)::text FROM pg_constraint WHERE conname IN ('saga_instances_cart_id_key', 'uni_saga_instances_cart_id')"); n != "0" {
		t.Error("legacy per-cart unique constraint still present")
	}
	if n := scalar(t, db, `SELECT count(*)::text FROM information_schema.columns
		WHERE table_schema = 'public' AND column_name IN ('created_at', 'updated_at', 'processed_at')
		AND data_type <> 'timestamp with time zone'`); n != "0" {
		t.Errorf("%s time columns are not timestamptz", n)
	}

	// The audit trigger is live: a saga insert is logged.
	if _, err := db.Exec(`INSERT INTO saga_instances (id, cart_id, current_step, status)
		VALUES (gen_random_uuid(), gen_random_uuid(), 'INVENTORY', 'IN_PROGRESS')`); err != nil {
		t.Fatalf("insert saga: %v", err)
	}
	if n := scalar(t, db, "SELECT count(*)::text FROM audit.logged_actions WHERE table_name = 'saga_instances' AND action = 'I'"); n != "1" {
		t.Errorf("audit rows = %s, want 1", n)
	}
}

func TestMigrate_FreshDatabase(t *testing.T) {
	url := startPG(t)
	if err := Migrate(url); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	db := openDB(t, url)
	assertFullSchema(t, db)

	// SQL-defined (not gorm-generated): gorm would make this column text.
	if got := scalar(t, db, "SELECT character_maximum_length::text FROM information_schema.columns WHERE table_name = 'saga_instances' AND column_name = 'current_step'"); got != "50" {
		t.Errorf("current_step length = %q, want 50 (SQL migration, not AutoMigrate)", got)
	}

	// A second start is a no-op.
	if err := Migrate(url); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
}

// TestMigrate_AdoptsAutoMigratedDatabase covers a deployment created by the
// former gorm AutoMigrate: tables exist (text columns, timestamptz, the
// uni_saga_instances_cart_id constraint) but there is no schema_migrations and
// no audit schema.
func TestMigrate_AdoptsAutoMigratedDatabase(t *testing.T) {
	url := startPG(t)
	db := openDB(t, url)
	for _, stmt := range []string{
		`CREATE TABLE saga_instances (id uuid PRIMARY KEY, cart_id uuid NOT NULL, customer_id uuid,
			current_step text NOT NULL, status text NOT NULL, payload jsonb, history jsonb,
			created_at timestamptz, updated_at timestamptz,
			CONSTRAINT uni_saga_instances_cart_id UNIQUE (cart_id))`,
		`CREATE TABLE outbox_events (id uuid PRIMARY KEY, topic text NOT NULL, payload jsonb NOT NULL,
			headers jsonb, status text DEFAULT 'PENDING', created_at timestamptz, processed_at timestamptz)`,
		`CREATE INDEX idx_outbox_events_status ON outbox_events (status)`,
		`INSERT INTO saga_instances (id, cart_id, current_step, status) VALUES (gen_random_uuid(), gen_random_uuid(), 'X', 'COMPLETED')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := Migrate(url); err != nil {
		t.Fatalf("Migrate over AutoMigrate schema: %v", err)
	}
	assertFullSchema(t, db)
	if n := scalar(t, db, "SELECT count(*)::text FROM saga_instances WHERE current_step = 'X'"); n != "1" {
		t.Error("existing data must survive adoption")
	}
}

func TestMigrate_ConvertsExistingTimestamps(t *testing.T) {
	url := startPG(t)
	// Apply up to 000003 only, load a value, then run the full set.
	old := fstest.MapFS{}
	for _, n := range []string{"000001_init_schema.up.sql", "000002_add_audit.up.sql", "000003_saga_aliases.up.sql"} {
		b, err := migrationsFS.ReadFile("migrations/" + n)
		if err != nil {
			t.Fatal(err)
		}
		old["migrations/"+n] = &fstest.MapFile{Data: b}
	}
	if err := migrateFrom(old, "migrations", url); err != nil {
		t.Fatal(err)
	}
	db := openDB(t, url)
	if _, err := db.Exec(`INSERT INTO outbox_events (id, topic, payload, created_at)
		VALUES (gen_random_uuid(), 't', '{}', '2026-01-02 03:04:05')`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(url); err != nil {
		t.Fatal(err)
	}
	got := scalar(t, db, "SELECT to_char(created_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS') FROM outbox_events")
	if got != "2026-01-02 03:04:05" {
		t.Errorf("created_at after conversion = %s", got)
	}
}

func TestMigrate_DownRestoresTimestamps(t *testing.T) {
	url := startPG(t)
	if err := Migrate(url); err != nil {
		t.Fatal(err)
	}
	db := openDB(t, url)
	down, err := migrationsFS.ReadFile("migrations/000004_timestamptz.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(down)); err != nil {
		t.Fatalf("down: %v", err)
	}
	if got := scalar(t, db, "SELECT data_type FROM information_schema.columns WHERE table_name = 'outbox_events' AND column_name = 'created_at'"); got != "timestamp without time zone" {
		t.Errorf("created_at type after down = %s", got)
	}
}

func TestMigrate_DirtyVersionIsReported(t *testing.T) {
	url := startPG(t)
	if err := Migrate(url); err != nil {
		t.Fatal(err)
	}
	db := openDB(t, url)
	if _, err := db.Exec("UPDATE schema_migrations SET version = 3, dirty = true"); err != nil {
		t.Fatal(err)
	}
	err := Migrate(url)
	if err == nil || !strings.Contains(err.Error(), "Dirty database version 3") {
		t.Errorf("want dirty-version error, got %v", err)
	}
}

func TestMigrateFrom_Errors(t *testing.T) {
	if err := migrateFrom(fstest.MapFS{}, "missing", "postgres://x"); err == nil || !strings.Contains(err.Error(), "open migrations") {
		t.Errorf("missing dir: got %v", err)
	}
	if err := migrateFrom(migrationsFS, "migrations", "nope://x"); err == nil || !strings.Contains(err.Error(), "create migrator") {
		t.Errorf("bad url: got %v", err)
	}
}
