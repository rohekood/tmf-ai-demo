package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	gormpostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/services/pocv/internal/adapter/repository"
)

// latestVersion is the highest migration version embedded in the binary.
func latestVersion(t *testing.T) int {
	t.Helper()
	files, err := fs.Glob(migrationsFS, "migrations/*.up.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("no embedded migrations: %v", err)
	}
	latest := 0
	for _, f := range files {
		n, err := strconv.Atoi(strings.SplitN(strings.TrimPrefix(f, "migrations/"), "_", 2)[0])
		if err != nil {
			t.Fatalf("bad migration name %s: %v", f, err)
		}
		latest = max(latest, n)
	}
	return latest
}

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
	want := fmt.Sprintf("%d/false", latestVersion(t))
	if v := scalar(t, db, "SELECT version::text || '/' || dirty::text FROM schema_migrations"); v != want {
		t.Errorf("schema_migrations = %s, want %s", v, want)
	}
	if n := scalar(t, db, `SELECT count(*)::text FROM pg_constraint
		WHERE contype = 'f' AND conrelid = 'saga_aliases'::regclass AND confrelid = 'saga_instances'::regclass`); n != "1" {
		t.Errorf("saga_aliases -> saga_instances foreign keys = %s, want 1", n)
	}
	for _, tbl := range []string{"saga_instances", "saga_aliases", "outbox_events"} {
		if scalar(t, db, "SELECT to_regclass($1)::text", "public."+tbl) == "" {
			t.Errorf("table %s missing", tbl)
		}
	}
	if got := scalar(t, db, `SELECT data_type || '/' || is_nullable FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'saga_instances' AND column_name = 'order_id'`); got != "uuid/YES" {
		t.Errorf("saga_instances.order_id = %q, want a nullable uuid column", got)
	}
	if got := scalar(t, db, `SELECT data_type || '/' || is_nullable FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'saga_instances' AND column_name = 'user_id'`); got != "text/NO" {
		t.Errorf("saga_instances.user_id = %q, want a NOT NULL text column", got)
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
	if def := scalar(t, db, "SELECT indexdef FROM pg_indexes WHERE indexname = 'uq_saga_instances_active_cart'"); !strings.Contains(def, "TIMED_OUT") {
		t.Errorf("active-cart index %q must treat TIMED_OUT as terminal", def)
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

// autoMigrate reproduces what the former gorm AutoMigrate startup did, using
// the real models: drop the legacy per-cart constraints, then AutoMigrate the
// three tables (this is the old repository.Migrate verbatim; the models have
// not changed since). The result has no schema_migrations and no audit schema.
func autoMigrate(t *testing.T, url string) {
	t.Helper()
	gdb, err := gorm.Open(gormpostgres.Open(url), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := gdb.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sqlDB.Close() }()
	for _, name := range []string{"saga_instances_cart_id_key", "uni_saga_instances_cart_id"} {
		if err := gdb.Exec("ALTER TABLE IF EXISTS saga_instances DROP CONSTRAINT IF EXISTS " + name).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := gdb.AutoMigrate(&repository.SagaTable{}, &repository.SagaAliasTable{}, &repository.OutboxTable{}); err != nil {
		t.Fatal(err)
	}
}

// TestMigrate_AdoptsAutoMigratedDatabase covers a deployment created by the
// former gorm AutoMigrate, generated from the real models (autoMigrate): text
// columns, timestamptz, no foreign key on saga_aliases, no schema_migrations,
// no audit schema. It also holds an orphan alias, which the FK migration must
// remove, and a valid alias, which must survive.
func TestMigrate_AdoptsAutoMigratedDatabase(t *testing.T) {
	url := startPG(t)
	autoMigrate(t, url)
	db := openDB(t, url)
	for _, stmt := range []string{
		`INSERT INTO saga_instances (id, cart_id, current_step, status)
			VALUES ('00000000-0000-0000-0000-000000000001', gen_random_uuid(), 'X', 'COMPLETED')`,
		`INSERT INTO saga_aliases (alias_id, saga_id)
			VALUES ('00000000-0000-0000-0000-0000000000a1', '00000000-0000-0000-0000-000000000001')`,
		`INSERT INTO saga_aliases (alias_id, saga_id)
			VALUES ('00000000-0000-0000-0000-0000000000a2', '00000000-0000-0000-0000-0000000000ff')`,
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
	if got := scalar(t, db, "SELECT string_agg(alias_id::text, ',') FROM saga_aliases"); got != "00000000-0000-0000-0000-0000000000a1" {
		t.Errorf("aliases after adoption = %q, want only the one with a saga", got)
	}
}

// TestMigrate_AdoptsLegacyConstraintDatabase covers an older AutoMigrate
// deployment (before the active-cart index and saga_aliases existed): the
// tables carry the uni_saga_instances_cart_id constraint. Hand-written because
// the old models are gone: it is the schema of the gorm tag removed in the
// saga id mismatch fix.
func TestMigrate_AdoptsLegacyConstraintDatabase(t *testing.T) {
	url := startPG(t)
	db := openDB(t, url)
	for _, stmt := range []string{
		`CREATE TABLE saga_instances (id uuid PRIMARY KEY, cart_id uuid NOT NULL, customer_id uuid,
			current_step text NOT NULL, status text NOT NULL, payload jsonb, history jsonb,
			created_at timestamptz, updated_at timestamptz,
			CONSTRAINT uni_saga_instances_cart_id UNIQUE (cart_id))`,
		`CREATE TABLE outbox_events (id uuid PRIMARY KEY, topic text NOT NULL, payload jsonb NOT NULL,
			headers jsonb, status text DEFAULT 'PENDING', created_at timestamptz, processed_at timestamptz)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := Migrate(url); err != nil {
		t.Fatalf("Migrate over legacy schema: %v", err)
	}
	assertFullSchema(t, db)
}

// schemaConstraints lists every constraint and index of the public schema in a
// comparable form.
func schemaConstraints(t *testing.T, db *sql.DB) []string {
	t.Helper()
	var out []string
	for _, q := range []string{
		`SELECT 'constraint ' || conrelid::regclass::text || ' ' || conname || ' ' || pg_get_constraintdef(oid)
			FROM pg_constraint WHERE connamespace = 'public'::regnamespace ORDER BY 1`,
		`SELECT 'index ' || indexname || ' ' || indexdef FROM pg_indexes WHERE schemaname = 'public' ORDER BY 1`,
	} {
		rows, err := db.Query(q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(s, "WHERE") {
				// The partial predicate is rendered with casts on a varchar column
				// ("((status)::text <> 'X'::text)") and without on text; same
				// predicate, so compare it without casts and parentheses.
				s = strings.NewReplacer("::text", "", "(", "", ")", "").Replace(s)
			}
			out = append(out, s)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		_ = rows.Close()
	}
	return out
}

// TestMigrate_FreshAndAdoptedSchemasMatch guards against drift: a fresh
// database and one adopted from the real AutoMigrate end with identical
// constraints and indexes. Column types still differ where the SQL migration
// is stricter than gorm (varchar(50) vs text, SQL defaults on timestamps);
// that known difference is pinned so any new drift fails here.
func TestMigrate_FreshAndAdoptedSchemasMatch(t *testing.T) {
	freshURL := startPG(t)
	if err := Migrate(freshURL); err != nil {
		t.Fatal(err)
	}
	adoptedURL := startPG(t)
	autoMigrate(t, adoptedURL)
	if err := Migrate(adoptedURL); err != nil {
		t.Fatal(err)
	}
	fresh, adopted := openDB(t, freshURL), openDB(t, adoptedURL)

	if f, a := strings.Join(schemaConstraints(t, fresh), "\n"), strings.Join(schemaConstraints(t, adopted), "\n"); f != a {
		t.Errorf("constraints/indexes differ\nfresh:\n%s\nadopted:\n%s", f, a)
	}

	// The exact definition of every column that differs between a fresh and
	// an adopted database, as "table.column type length nullable default".
	// Anything else differing, or these differing in any other way (a
	// nullability change, a dropped column, another type), fails the test.
	wantFresh := map[string]string{
		"saga_instances.current_step": "saga_instances.current_step character varying 50 NO ",
		"saga_instances.status":       "saga_instances.status character varying 50 NO ",
		"saga_instances.created_at":   "saga_instances.created_at timestamp with time zone  YES CURRENT_TIMESTAMP",
		"saga_instances.updated_at":   "saga_instances.updated_at timestamp with time zone  YES CURRENT_TIMESTAMP",
		"outbox_events.topic":         "outbox_events.topic character varying 255 NO ",
		"outbox_events.status":        "outbox_events.status character varying 50 YES 'PENDING'::character varying",
		"outbox_events.created_at":    "outbox_events.created_at timestamp with time zone  YES CURRENT_TIMESTAMP",
	}
	wantAdopted := map[string]string{
		"saga_instances.current_step": "saga_instances.current_step text  NO ",
		"saga_instances.status":       "saga_instances.status text  NO ",
		"saga_instances.created_at":   "saga_instances.created_at timestamp with time zone  YES ",
		"saga_instances.updated_at":   "saga_instances.updated_at timestamp with time zone  YES ",
		"outbox_events.topic":         "outbox_events.topic text  NO ",
		"outbox_events.status":        "outbox_events.status text  YES 'PENDING'::text",
		"outbox_events.created_at":    "outbox_events.created_at timestamp with time zone  YES ",
	}
	const cols = `SELECT table_name || '.' || column_name || ' ' || data_type || ' ' || coalesce(character_maximum_length::text, '') ||
		' ' || is_nullable || ' ' || coalesce(column_default, '')
		FROM information_schema.columns WHERE table_schema = 'public' ORDER BY 1`
	columns := func(db *sql.DB) map[string]string {
		m := map[string]string{}
		rows, err := db.Query(cols)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			m[strings.SplitN(s, " ", 2)[0]] = s
		}
		return m
	}
	f, a := columns(fresh), columns(adopted)
	for name, def := range f {
		if want, allowed := wantFresh[name]; allowed {
			if def != want {
				t.Errorf("fresh %s\n got: %q\nwant: %q", name, def, want)
			}
			if a[name] != wantAdopted[name] {
				t.Errorf("adopted %s\n got: %q\nwant: %q", name, a[name], wantAdopted[name])
			}
		} else if a[name] != def {
			t.Errorf("unexpected column drift %s\nfresh:   %q\nadopted: %q", name, def, a[name])
		}
	}
	for name := range a {
		if _, ok := f[name]; !ok {
			t.Errorf("adopted-only column: %s", a[name])
		}
	}
	for name := range wantFresh {
		if _, ok := f[name]; !ok {
			t.Errorf("allow-listed column %s missing from the fresh schema", name)
		}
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

func execMigrationFile(t *testing.T, db *sql.DB, name string) error {
	t.Helper()
	b, err := migrationsFS.ReadFile("migrations/" + name)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(string(b))
	return err
}

// TestMigrate_DownPolicy pins the down-migration policy: reversible downs
// (000002, 000004, 000005, 000006, 000007, 000008, 000009, 000010, 000011, 000012, 000013, 000014) work, and the destructive ones (000001, 000003)
// refuse explicitly instead of failing on data or silently losing it.
func TestMigrate_DownPolicy(t *testing.T) {
	url := startPG(t)
	if err := Migrate(url); err != nil {
		t.Fatal(err)
	}
	db := openDB(t, url)

	// Several sagas for one cart (terminal plus active), the case that broke
	// the old 000003 down.
	cart := "00000000-0000-0000-0000-0000000000c1"
	for i, st := range []string{"COMPLETED", "IN_PROGRESS"} {
		if _, err := db.Exec(`INSERT INTO saga_instances (id, cart_id, current_step, status) VALUES (gen_random_uuid(), $1, 'S', $2)`, cart, st); err != nil {
			t.Fatalf("saga %d: %v", i, err)
		}
	}
	for _, f := range []string{"000003_saga_aliases.down.sql", "000001_init_schema.down.sql"} {
		err := execMigrationFile(t, db, f)
		if err == nil || !strings.Contains(err.Error(), "irreversible") {
			t.Errorf("%s: want irreversible error, got %v", f, err)
		}
	}
	if n := scalar(t, db, "SELECT count(*)::text FROM saga_instances"); n != "2" {
		t.Errorf("irreversible downs must leave data untouched, sagas = %s", n)
	}

	if err := execMigrationFile(t, db, "000005_saga_aliases_fk.down.sql"); err != nil {
		t.Fatalf("000005 down: %v", err)
	}
	if n := scalar(t, db, "SELECT count(*)::text FROM pg_constraint WHERE conname = 'saga_aliases_saga_id_fkey'"); n != "0" {
		t.Error("000005 down must drop the foreign key")
	}
	// The up migration is idempotent over its own down.
	if err := execMigrationFile(t, db, "000005_saga_aliases_fk.up.sql"); err != nil {
		t.Fatalf("000005 up after down: %v", err)
	}
	if n := scalar(t, db, "SELECT count(*)::text FROM pg_constraint WHERE conname = 'saga_aliases_saga_id_fkey'"); n != "1" {
		t.Error("000005 up must restore the foreign key")
	}

	// 000006 adds saga_instances.order_id; its down drops it and the up is idempotent over that.
	const orderIDColumn = `SELECT count(*)::text FROM information_schema.columns
		WHERE table_name = 'saga_instances' AND column_name = 'order_id'`
	if err := execMigrationFile(t, db, "000006_saga_order_id.down.sql"); err != nil {
		t.Fatalf("000006 down: %v", err)
	}
	if n := scalar(t, db, orderIDColumn); n != "0" {
		t.Error("000006 down must drop order_id")
	}
	if err := execMigrationFile(t, db, "000006_saga_order_id.up.sql"); err != nil {
		t.Fatalf("000006 up after down: %v", err)
	}
	if err := execMigrationFile(t, db, "000006_saga_order_id.up.sql"); err != nil {
		t.Fatalf("000006 up is not idempotent: %v", err)
	}
	if n := scalar(t, db, orderIDColumn); n != "1" {
		t.Error("000006 up must restore order_id")
	}

	// 000007 adds saga_instances.user_id; same down/up round trip.
	const userIDColumn = `SELECT count(*)::text FROM information_schema.columns
		WHERE table_name = 'saga_instances' AND column_name = 'user_id'`
	if err := execMigrationFile(t, db, "000007_saga_user_id.down.sql"); err != nil {
		t.Fatalf("000007 down: %v", err)
	}
	if n := scalar(t, db, userIDColumn); n != "0" {
		t.Error("000007 down must drop user_id")
	}
	for i := 0; i < 2; i++ {
		if err := execMigrationFile(t, db, "000007_saga_user_id.up.sql"); err != nil {
			t.Fatalf("000007 up (run %d): %v", i, err)
		}
	}
	if n := scalar(t, db, userIDColumn); n != "1" {
		t.Error("000007 up must restore user_id")
	}

	// 000008 makes TIMED_OUT terminal in the active-cart index; down restores the old
	// predicate, and the up is idempotent over it.
	const activeIndex = "SELECT indexdef FROM pg_indexes WHERE indexname = 'uq_saga_instances_active_cart'"
	if err := execMigrationFile(t, db, "000008_saga_timed_out_terminal.down.sql"); err != nil {
		t.Fatalf("000008 down: %v", err)
	}
	if def := scalar(t, db, activeIndex); strings.Contains(def, "TIMED_OUT") || def == "" {
		t.Errorf("000008 down must restore the old index, got %q", def)
	}
	for i := 0; i < 2; i++ {
		if err := execMigrationFile(t, db, "000008_saga_timed_out_terminal.up.sql"); err != nil {
			t.Fatalf("000008 up (run %d): %v", i, err)
		}
	}
	if def := scalar(t, db, activeIndex); !strings.Contains(def, "TIMED_OUT") {
		t.Errorf("000008 up must make TIMED_OUT terminal, got %q", def)
	}

	// 000009 adds compensation_attempts and widens the stale-saga index to
	// COMPENSATING; down narrows and drops, and the up is idempotent over both.
	const attemptsColumn = `SELECT count(*)::text FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'saga_instances' AND column_name = 'compensation_attempts'`
	const staleIndex = "SELECT indexdef FROM pg_indexes WHERE indexname = 'idx_saga_instances_pending_updated'"
	if err := execMigrationFile(t, db, "000009_saga_compensation_attempts.down.sql"); err != nil {
		t.Fatalf("000009 down: %v", err)
	}
	if n := scalar(t, db, attemptsColumn); n != "0" {
		t.Error("000009 down must drop compensation_attempts")
	}
	if def := scalar(t, db, staleIndex); strings.Contains(def, "COMPENSATING") || def == "" {
		t.Errorf("000009 down must restore the narrow stale index, got %q", def)
	}
	for i := 0; i < 2; i++ {
		if err := execMigrationFile(t, db, "000009_saga_compensation_attempts.up.sql"); err != nil {
			t.Fatalf("000009 up (run %d): %v", i, err)
		}
	}
	if n := scalar(t, db, attemptsColumn); n != "1" {
		t.Error("000009 up must restore compensation_attempts")
	}
	if def := scalar(t, db, staleIndex); !strings.Contains(def, "COMPENSATING") {
		t.Errorf("000009 up must cover COMPENSATING, got %q", def)
	}

	// 000010 adds the outbox retry columns; down folds DEAD and SKIPPED_STALE back into FAILED and drops them, and
	// the up is idempotent. Rows that were FAILED before it (never retried) are due immediately.
	const outboxCols = `SELECT count(*)::text FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'outbox_events' AND column_name IN ('attempts', 'next_attempt_at')`
	const outboxIdx = "SELECT count(*)::text FROM pg_indexes WHERE indexname = 'idx_outbox_events_failed_next_attempt'"
	if _, err := db.Exec(`INSERT INTO outbox_events (id, topic, payload, status) VALUES
		(gen_random_uuid(), 'dead', '{}', 'DEAD'), (gen_random_uuid(), 'stale', '{}', 'SKIPPED_STALE'), (gen_random_uuid(), 'old', '{}', 'FAILED')`); err != nil {
		t.Fatal(err)
	}
	if err := execMigrationFile(t, db, "000010_outbox_retry.down.sql"); err != nil {
		t.Fatalf("000010 down: %v", err)
	}
	if n := scalar(t, db, outboxCols); n != "0" {
		t.Error("000010 down must drop the retry columns")
	}
	if n := scalar(t, db, outboxIdx); n != "0" {
		t.Error("000010 down must drop the retry index")
	}
	if n := scalar(t, db, "SELECT count(*)::text FROM outbox_events WHERE status = 'FAILED'"); n != "3" {
		t.Errorf("000010 down must fold DEAD and SKIPPED_STALE into FAILED, got %s FAILED rows", n)
	}
	for i := 0; i < 2; i++ {
		if err := execMigrationFile(t, db, "000010_outbox_retry.up.sql"); err != nil {
			t.Fatalf("000010 up (run %d): %v", i, err)
		}
	}
	if n := scalar(t, db, outboxCols); n != "2" {
		t.Error("000010 up must add attempts and next_attempt_at")
	}
	if n := scalar(t, db, outboxIdx); n != "1" {
		t.Error("000010 up must create the retry index")
	}
	if got := scalar(t, db, "SELECT min(attempts)::text || '/' || count(next_attempt_at)::text FROM outbox_events"); got != "0/0" {
		t.Errorf("existing rows must have 0 attempts and no retry time, got %s", got)
	}

	// 000011 adds the partial index the outbox pruner uses to find PUBLISHED rows by age; down drops it and
	// the up is idempotent over both.
	const publishedIdx = "SELECT COALESCE(max(indexdef), '') FROM pg_indexes WHERE indexname = 'idx_outbox_published'"
	def := scalar(t, db, publishedIdx)
	if !strings.Contains(def, "(created_at)") || !strings.Contains(def, "WHERE") || !strings.Contains(def, "'PUBLISHED'") {
		t.Errorf("000011 up must index created_at for PUBLISHED rows only, got %q", def)
	}
	if err := execMigrationFile(t, db, "000011_outbox_published_index.down.sql"); err != nil {
		t.Fatalf("000011 down: %v", err)
	}
	if def := scalar(t, db, publishedIdx); def != "" {
		t.Errorf("000011 down must drop the index, got %q", def)
	}
	for i := 0; i < 2; i++ {
		if err := execMigrationFile(t, db, "000011_outbox_published_index.up.sql"); err != nil {
			t.Fatalf("000011 up (run %d): %v", i, err)
		}
	}
	if got := scalar(t, db, publishedIdx); got != def {
		t.Errorf("000011 up must recreate the same index, got %q want %q", got, def)
	}

	// 000012 adds saga_instances.payment_method_token and keeps it out of the audit trail; down drops the
	// column and restores the audit function of 000002 (whole rows); the up is idempotent.
	const tokenColumn = `SELECT count(*)::text FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'saga_instances' AND column_name = 'payment_method_token'`
	const auditFn = "SELECT pg_get_functiondef('audit.if_modified_func'::regproc)"
	if def := scalar(t, db, auditFn); !strings.Contains(def, "payment_method_token") {
		t.Error("000012 up must keep payment_method_token out of the audit rows")
	}
	if err := execMigrationFile(t, db, "000012_saga_payment_method_token.down.sql"); err != nil {
		t.Fatalf("000012 down: %v", err)
	}
	if n := scalar(t, db, tokenColumn); n != "0" {
		t.Error("000012 down must drop payment_method_token")
	}
	if def := scalar(t, db, auditFn); strings.Contains(def, "payment_method_token") {
		t.Error("000012 down must restore the audit function of 000002")
	}
	for i := 0; i < 2; i++ {
		if err := execMigrationFile(t, db, "000012_saga_payment_method_token.up.sql"); err != nil {
			t.Fatalf("000012 up (run %d): %v", i, err)
		}
	}
	if n := scalar(t, db, tokenColumn); n != "1" {
		t.Error("000012 up must add payment_method_token")
	}
	if def := scalar(t, db, auditFn); !strings.Contains(def, "payment_method_token") {
		t.Error("000012 up must exclude payment_method_token from the audit rows")
	}

	// 000013 adds the partial index of HELD sagas (the monitor's review SLA sweep); down drops it;
	// the up is idempotent.
	const heldIdx = `SELECT count(*)::text FROM pg_indexes WHERE tablename = 'saga_instances' AND indexname = 'idx_saga_instances_held'
		AND indexdef LIKE '%(id)%' AND indexdef LIKE '%HELD%'`
	if n := scalar(t, db, heldIdx); n != "1" {
		t.Error("000013 up must create the HELD partial index")
	}
	if err := execMigrationFile(t, db, "000013_saga_held_index.down.sql"); err != nil {
		t.Fatalf("000013 down: %v", err)
	}
	if n := scalar(t, db, heldIdx); n != "0" {
		t.Error("000013 down must drop the HELD index")
	}
	for i := 0; i < 2; i++ {
		if err := execMigrationFile(t, db, "000013_saga_held_index.up.sql"); err != nil {
			t.Fatalf("000013 up (run %d): %v", i, err)
		}
	}
	if n := scalar(t, db, heldIdx); n != "1" {
		t.Error("000013 up must recreate the HELD index")
	}

	// 000014 drops ref-less expiry marks (and their re-send / stuck entries) from HELD sagas only;
	// a mark with a ref, a HELD saga without a mark and a non-HELD saga keep their history; idempotent.
	const refless = `[{"event":"credit-review-held"},{"event":"credit-review-expiry-requested"},{"event":"credit-review-expiry-resent"},{"event":"credit-review-expiry-stuck"},{"event":"other"}]`
	const withRef = `[{"event":"credit-review-held"},{"event":"credit-review-expiry-requested","ref":"abcd"}]`
	const emptyRef = `[{"event":"credit-review-expiry-requested","ref":""}]`
	for id, row := range map[string][2]string{
		"00000000-0000-0000-0000-0000000000a1": {"HELD", refless},
		"00000000-0000-0000-0000-0000000000a2": {"HELD", withRef},
		"00000000-0000-0000-0000-0000000000a3": {"FAILED", refless},
		"00000000-0000-0000-0000-0000000000a4": {"HELD", emptyRef},
		"00000000-0000-0000-0000-0000000000a5": {"HELD", `{"not":"an array"}`},
	} {
		if _, err := db.Exec(`INSERT INTO saga_instances (id, cart_id, current_step, status, history) VALUES ($1, gen_random_uuid(), 'S', $2, $3::jsonb)`, id, row[0], row[1]); err != nil {
			t.Fatalf("000014 saga %s: %v", id, err)
		}
	}
	if err := execMigrationFile(t, db, "000014_saga_expiry_mark_refs.down.sql"); err != nil {
		t.Fatalf("000014 down: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := execMigrationFile(t, db, "000014_saga_expiry_mark_refs.up.sql"); err != nil {
			t.Fatalf("000014 up (run %d): %v", i, err)
		}
		hist := func(id string) string {
			return scalar(t, db, "SELECT history::text FROM saga_instances WHERE id = $1", id)
		}
		if got := hist("00000000-0000-0000-0000-0000000000a1"); got != `[{"event": "credit-review-held"}, {"event": "other"}]` {
			t.Errorf("000014 up (run %d) must drop the ref-less mark and its follow-ups from a HELD saga, got %s", i, got)
		}
		if got := hist("00000000-0000-0000-0000-0000000000a2"); got != `[{"event": "credit-review-held"}, {"ref": "abcd", "event": "credit-review-expiry-requested"}]` {
			t.Errorf("000014 up (run %d) must keep a mark with a ref, got %s", i, got)
		}
		if got := hist("00000000-0000-0000-0000-0000000000a3"); !strings.Contains(got, "expiry-requested") {
			t.Errorf("000014 up (run %d) must not touch a non-HELD saga, got %s", i, got)
		}
		if got := hist("00000000-0000-0000-0000-0000000000a4"); got != "[]" {
			t.Errorf("000014 up (run %d) must treat an empty ref as ref-less, got %s", i, got)
		}
		if got := hist("00000000-0000-0000-0000-0000000000a5"); got != `{"not": "an array"}` {
			t.Errorf("000014 up (run %d) must skip a history that is not an array, got %s", i, got)
		}
	}

	if err := execMigrationFile(t, db, "000002_add_audit.down.sql"); err != nil {
		t.Fatalf("000002 down: %v", err)
	}
	if n := scalar(t, db, "SELECT count(*)::text FROM pg_trigger WHERE tgname = 'audit_trigger_saga'"); n != "0" {
		t.Error("000002 down must drop the audit trigger")
	}
}

// releaseNoteSQL returns the first ```sql block under the "Re-running the cleanup"
// heading of services/pocv/docs/RELEASE_NOTES.md.
func releaseNoteSQL(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../../docs/RELEASE_NOTES.md")
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := cleanupSQLFromNotes(string(b))
	if err != nil {
		t.Fatal(err)
	}
	return stmt
}

// headingLevel returns the markdown heading level of line (its leading '#' count), or 0
// when the line is not a heading.
func headingLevel(line string) int {
	n := len(line) - len(strings.TrimLeft(line, "#"))
	if n == 0 || n == len(line) || line[n] != ' ' {
		return 0
	}
	return n
}

// cleanupSQLFromNotes extracts the first ```sql block of the "Re-running the cleanup"
// section. The section ends at the next heading of the same or a higher level than its own
// (read from the document), so a deeper sub-heading does not cut it; lines inside a fenced
// block are never headings, so a '#' line in the sql block does not cut it either.
//
// It is not a CommonMark parser; it reads one repo-owned file and supports only this subset:
// ATX headings ('#'..'######' followed by a space) whose title ends the heading line, and a
// fence starting at column 0 with ```. Other forms (tilde or indented fences, closing-'#'
// headings) are not recognised and make the helper error rather than return a wrong
// statement; see TestCleanupSQLFromNotesSupportedSubset.
func cleanupSQLFromNotes(doc string) (string, error) {
	lines := strings.Split(doc, "\n")
	start, level := -1, 0
	for i, l := range lines {
		if lv := headingLevel(l); lv > 0 && strings.HasSuffix(l, " Re-running the cleanup") {
			start, level = i, lv
			break
		}
	}
	if start < 0 {
		return "", errors.New("release notes lack the 'Re-running the cleanup' section")
	}
	inFence, inSQL := false, false
	var stmt []string
	for _, l := range lines[start+1:] {
		switch {
		case inSQL && l == "```":
			return strings.Join(stmt, "\n") + "\n", nil
		case inSQL:
			stmt = append(stmt, l)
		case inFence:
			inFence = !strings.HasPrefix(l, "```")
		case strings.HasPrefix(l, "```"):
			inSQL = l == "```sql"
			inFence = !inSQL
		case headingLevel(l) > 0 && headingLevel(l) <= level:
			return "", errors.New("the 'Re-running the cleanup' section lacks the sql block")
		}
	}
	if inSQL {
		return "", errors.New("unterminated sql block")
	}
	return "", errors.New("the 'Re-running the cleanup' section lacks the sql block")
}

// TestCleanupSQLFromNotes pins the section bound: a sql block in a later section must
// not be picked when the cleanup section lost its own block, and the first block wins
// inside the section.
func TestCleanupSQLFromNotes(t *testing.T) {
	const head = "## X\n\n### Re-running the cleanup\n\ntext\n\n"
	cases := []struct {
		name, doc, want, wantErr string
	}{
		{"own block", head + "```sql\nSELECT 1;\n```\n\n### Next\n\n```sql\nSELECT 2;\n```\n", "SELECT 1;\n", ""},
		{"later section block ignored", head + "no block\n\n### Next\n\n```sql\nSELECT 2;\n```\n", "", "lacks the sql block"},
		{"no section", "## X\n```sql\nSELECT 2;\n```\n", "", "lack the 'Re-running"},
		{"deeper sub-heading before block", head + "#### Detail\n\n```sql\nSELECT 1;\n```\n", "SELECT 1;\n", ""},
		{"heading first line after title", "## X\n\n### Re-running the cleanup\n#### Detail\n```sql\nSELECT 1;\n```\n", "SELECT 1;\n", ""},
		{"hash line inside block", head + "```sql\n# not a heading\nSELECT 1;\n```\n", "# not a heading\nSELECT 1;\n", ""},
		{"same-level heading ends section", head + "### Next\n```sql\nSELECT 2;\n```\n", "", "lacks the sql block"},
		{"higher-level heading ends section", head + "## Next\n```sql\nSELECT 2;\n```\n", "", "lacks the sql block"},
		{"other fence skipped", head + "```text\n### fake\n```\n```sql\nSELECT 1;\n```\n", "SELECT 1;\n", ""},
		{"not a heading", head + "#nospace\n```sql\nSELECT 1;\n```\n", "SELECT 1;\n", ""},
		{"unterminated", head + "```sql\nSELECT 1;\n", "", "unterminated"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := cleanupSQLFromNotes(c.doc)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, c.wantErr)
				}
				return
			}
			if err != nil || got != c.want {
				t.Fatalf("got %q, %v; want %q", got, err, c.want)
			}
		})
	}
}

// TestCleanupSQLFromNotesSupportedSubset pins the markdown subset the helper supports: the
// column-0 ``` fence and a title at the end of the heading line work, and the unsupported
// CommonMark forms fail loudly instead of yielding a wrong statement.
func TestCleanupSQLFromNotesSupportedSubset(t *testing.T) {
	const sect = "### Re-running the cleanup\n\n"
	cases := []struct {
		name, doc, want, wantErr string
	}{
		{"backtick fence at column 0", sect + "```sql\nSELECT 1;\n```\n", "SELECT 1;\n", ""},
		{"any ATX level", "###### Re-running the cleanup\n```sql\nSELECT 1;\n```\n", "SELECT 1;\n", ""},
		{"tilde fence", sect + "~~~sql\nSELECT 1;\n~~~\n", "", "lacks the sql block"},
		{"indented fence", sect + "  ```sql\nSELECT 1;\n  ```\n", "", "lacks the sql block"},
		{"closing-# heading", "### Re-running the cleanup ###\n```sql\nSELECT 1;\n```\n", "", "lack the 'Re-running"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := cleanupSQLFromNotes(c.doc)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, c.wantErr)
				}
				return
			}
			if err != nil || got != c.want {
				t.Fatalf("got %q, %v; want %q", got, err, c.want)
			}
		})
	}
}

// TestReleaseNoteCleanupMatchesMigration000014 runs the operator snippet from the release
// note against a real Postgres and requires the same outcome as migration 000014's up file
// (ref-less mark and its resent/stuck entries dropped from HELD sagas, ref'd mark kept),
// and that a second run changes nothing.
func TestReleaseNoteCleanupMatchesMigration000014(t *testing.T) {
	url := startPG(t)
	if err := Migrate(url); err != nil {
		t.Fatal(err)
	}
	db := openDB(t, url)

	seed := map[string][2]string{
		"00000000-0000-0000-0000-0000000000b1": {"HELD", `[{"event":"credit-review-held"},{"event":"credit-review-expiry-requested"},{"event":"credit-review-expiry-resent"},{"event":"credit-review-expiry-stuck"},{"event":"other"}]`},
		"00000000-0000-0000-0000-0000000000b2": {"HELD", `[{"event":"credit-review-held"},{"event":"credit-review-expiry-requested","ref":"abcd"},{"event":"credit-review-expiry-resent","ref":"abcd"}]`},
		"00000000-0000-0000-0000-0000000000b3": {"FAILED", `[{"event":"credit-review-expiry-requested"}]`},
		"00000000-0000-0000-0000-0000000000b4": {"HELD", `[{"event":"credit-review-expiry-requested","ref":""}]`},
		"00000000-0000-0000-0000-0000000000b5": {"HELD", `{"not":"an array"}`},
	}
	for id, row := range seed {
		if _, err := db.Exec(`INSERT INTO saga_instances (id, cart_id, current_step, status, history) VALUES ($1, gen_random_uuid(), 'S', $2, $3::jsonb)`, id, row[0], row[1]); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}
	histories := func() map[string]string {
		out := map[string]string{}
		for id := range seed {
			out[id] = scalar(t, db, "SELECT history::text FROM saga_instances WHERE id = $1", id)
		}
		return out
	}
	reset := func() {
		for id, row := range seed {
			if _, err := db.Exec(`UPDATE saga_instances SET history = $2::jsonb WHERE id = $1`, id, row[1]); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := execMigrationFile(t, db, "000014_saga_expiry_mark_refs.up.sql"); err != nil {
		t.Fatal(err)
	}
	want := histories()
	if want["00000000-0000-0000-0000-0000000000b1"] != `[{"event": "credit-review-held"}, {"event": "other"}]` {
		t.Fatalf("migration outcome unexpected: %v", want)
	}

	reset()
	snippet := releaseNoteSQL(t)
	if _, err := db.Exec(snippet); err != nil {
		t.Fatalf("release-note snippet: %v", err)
	}
	got := histories()
	for id, w := range want {
		if got[id] != w {
			t.Errorf("saga %s: snippet gave %s, migration gave %s", id, got[id], w)
		}
	}
	if _, err := db.Exec(snippet); err != nil {
		t.Fatalf("release-note snippet, second run: %v", err)
	}
	again := histories()
	for id, w := range got {
		if again[id] != w {
			t.Errorf("saga %s: second run changed %s to %s", id, w, again[id])
		}
	}
}

// TestMigrate_IrreversibleDownRecovery pins the documented recovery
// (services/pocv/docs/ARCHITECTURE.md): golang-migrate records the target
// version as dirty before it runs a down file, so a refused (irreversible)
// down leaves schema_migrations at N-1 dirty with the schema untouched, and
// "migrate force N" (N = the irreversible version) restores a clean state.
func TestMigrate_IrreversibleDownRecovery(t *testing.T) {
	url := startPG(t)
	if err := migrateTo(t, url, 3); err != nil {
		t.Fatal(err)
	}
	db := openDB(t, url)
	src, err := iofs.New(migrationsFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.Close() }()

	if err := m.Steps(-1); err == nil || !strings.Contains(err.Error(), "irreversible") {
		t.Fatalf("down past 000003: want irreversible error, got %v", err)
	}
	if v := scalar(t, db, "SELECT version::text || '/' || dirty::text FROM schema_migrations"); v != "2/true" {
		t.Fatalf("after refused down schema_migrations = %s, want 2/true", v)
	}
	if scalar(t, db, "SELECT to_regclass('public.saga_aliases')::text") == "" {
		t.Fatal("refused down must leave saga_aliases in place")
	}
	if err := Migrate(url); err == nil || !strings.Contains(err.Error(), "Dirty database version 2") {
		t.Fatalf("service must refuse to start while dirty, got %v", err)
	}

	// The documented recovery: force the version actually applied.
	if err := m.Force(3); err != nil {
		t.Fatal(err)
	}
	if v := scalar(t, db, "SELECT version::text || '/' || dirty::text FROM schema_migrations"); v != "3/false" {
		t.Fatalf("after force 3 schema_migrations = %s, want 3/false", v)
	}
	if err := Migrate(url); err != nil {
		t.Fatalf("Up after force 3: %v", err)
	}
	assertFullSchema(t, db)
}

// migrateTo applies the migrations up to and including version n.
func migrateTo(t *testing.T, url string, n int) error {
	t.Helper()
	src, err := iofs.New(migrationsFS, "migrations")
	if err != nil {
		return err
	}
	m, err := migrate.NewWithSourceInstance("iofs", src, url)
	if err != nil {
		return err
	}
	defer func() { _, _ = m.Close() }()
	return m.Migrate(uint(n))
}

// lockingDDL matches the statements that take a lock which queues behind (and then blocks) every
// other transaction on the table: index builds and drops, and ALTER TABLE.
var lockingDDL = regexp.MustCompile(`(?im)^\s*(CREATE\s+(UNIQUE\s+)?INDEX|DROP\s+INDEX|ALTER\s+TABLE)\b`)

// lockTimeoutSet matches the transaction-local setting golang-migrate's per-file transaction needs.
var lockTimeoutSet = regexp.MustCompile(`(?im)^\s*SET\s+LOCAL\s+lock_timeout\s*=`)

// legacyMigrationsWithoutLockTimeout is the last migration that predates the rule: a migration
// at or below it was already applied everywhere and is not rewritten. Every later one that runs
// locking DDL must set lock_timeout so a long transaction cannot stall every replica's startup.
const legacyMigrationsWithoutLockTimeout = 12

// Every migration after the legacy ones that runs CREATE INDEX, DROP INDEX or ALTER TABLE carries
// SET LOCAL lock_timeout (up and down files alike).
func TestMigrations_LockingDDLCarriesLockTimeout(t *testing.T) {
	files, err := fs.Glob(migrationsFS, "migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("no embedded migrations: %v", err)
	}
	checked := 0
	for _, f := range files {
		body, err := fs.ReadFile(migrationsFS, f)
		if err != nil {
			t.Fatal(err)
		}
		if err := checkLockTimeout(f, string(body)); err != nil {
			t.Error(err)
		}
		if n := migrationNumber(f); n > legacyMigrationsWithoutLockTimeout && lockingDDL.Match(body) {
			checked++
		}
	}
	if checked == 0 {
		t.Error("no migration after the legacy ones runs locking DDL: the check is not exercised (000013 is expected to)")
	}
}

func migrationNumber(file string) int {
	n, _ := strconv.Atoi(strings.SplitN(strings.TrimPrefix(file, "migrations/"), "_", 2)[0])
	return n
}

// checkLockTimeout reports a migration file that needs lock_timeout and lacks it, or sets it only
// after the first locking statement (the setting must come first to apply).
func checkLockTimeout(file, body string) error {
	if migrationNumber(file) <= legacyMigrationsWithoutLockTimeout {
		return nil
	}
	ddl := lockingDDL.FindStringIndex(body)
	if ddl == nil {
		return nil
	}
	set := lockTimeoutSet.FindStringIndex(body)
	if set == nil {
		return fmt.Errorf("%s runs locking DDL without SET LOCAL lock_timeout", file)
	}
	if set[0] > ddl[0] {
		return fmt.Errorf("%s sets lock_timeout after its first locking statement", file)
	}
	return nil
}

func TestCheckLockTimeout(t *testing.T) {
	cases := []struct {
		name, file, body string
		wantErr          bool
	}{
		{"legacy file is exempt", "migrations/000012_x.up.sql", "CREATE INDEX i ON t (a);", false},
		{"index without timeout", "migrations/000014_x.up.sql", "CREATE INDEX i ON t (a);", true},
		{"unique index without timeout", "migrations/000014_x.up.sql", "CREATE UNIQUE INDEX i ON t (a);", true},
		{"alter table without timeout", "migrations/000014_x.up.sql", "ALTER TABLE t ADD COLUMN a int;", true},
		{"drop index without timeout", "migrations/000014_x.down.sql", "DROP INDEX IF EXISTS i;", true},
		{"timeout first", "migrations/000014_x.up.sql", "SET LOCAL lock_timeout = '5s';\nCREATE INDEX i ON t (a);", false},
		{"timeout after the ddl", "migrations/000014_x.up.sql", "CREATE INDEX i ON t (a);\nSET LOCAL lock_timeout = '5s';", true},
		{"no locking ddl", "migrations/000014_x.up.sql", "UPDATE t SET a = 1;", false},
		{"commented mention is not ddl", "migrations/000014_x.up.sql", "-- CREATE INDEX later\nUPDATE t SET a = 1;", false},
	}
	for _, c := range cases {
		if err := checkLockTimeout(c.file, c.body); (err != nil) != c.wantErr {
			t.Errorf("%s: err = %v, want error %v", c.name, err, c.wantErr)
		}
	}
}
