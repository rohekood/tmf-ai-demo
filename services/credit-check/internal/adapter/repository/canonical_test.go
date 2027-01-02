package repository_test

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/credit-check/internal/adapter/repository"
	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
)

// The customer id is stored and matched in its canonical form (lower case, hyphenated uuid), the
// form the tombstone ledger and the confirmation use, so an erase by one form of an id finds what
// was written under another (PERSONAL_DATA.md 4.13).
const (
	upperID = "0A1B2C3D-0000-4000-8000-ABCDEF012345"
	lowerID = "0a1b2c3d-0000-4000-8000-abcdef012345"
)

// auditMentionsFold counts the audit rows that still hold text, whatever its case.
func auditMentionsFold(t *testing.T, db *gorm.DB, text string) int64 {
	t.Helper()
	like := "%" + text + "%"
	return count(t, db, `SELECT count(*) FROM audit.logged_actions
		WHERE original_data::text ILIKE ? OR new_data::text ILIKE ? OR query ILIKE ? OR user_name ILIKE ?`, like, like, like, like)
}

func grantUpper(t *testing.T, db *gorm.DB) domain.Exemption {
	t.Helper()
	e, err := repository.NewExemptionStore(db, testKeys).Create(context.Background(), "op-1", domain.Exemption{
		CustomerID: upperID, Currency: "ALL", Reason: "friend of Jane Doe", GrantedBy: "op-1", ValidFrom: time.Now().Add(-time.Hour),
	})
	require.NoError(t, err)
	return e
}

func TestCanonical_ExemptionIsStoredAndMatchedInTheCanonicalForm(t *testing.T) {
	db := migrated(t, "canon_exemption")
	ctx := context.Background()
	store := repository.NewExemptionStore(db, testKeys)

	e := grantUpper(t, db)

	assert.Equal(t, lowerID, e.CustomerID)
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM credit_exemptions WHERE customer_id = ?`, lowerID))
	for _, form := range []string{upperID, lowerID, "{" + upperID + "}"} {
		active, err := store.ActiveFor(ctx, form)
		require.NoError(t, err)
		assert.Len(t, active, 1, form)
		listed, _, err := store.List(ctx, ports.ExemptionQuery{CustomerID: form, Limit: 10})
		require.NoError(t, err)
		assert.Len(t, listed, 1, form)
	}
}

func TestCanonical_FindReadsTheRowUnderAnyFormOfTheId(t *testing.T) {
	db := migrated(t, "canon_find")
	seedHistory(t, db, lowerID, 2, 10)

	got, err := repository.NewHistoryStore(db).Find(context.Background(), upperID)

	require.NoError(t, err)
	assert.Equal(t, 2, got.DefaultsLast24Months)
}

func TestCanonical_CustomerEventsWriteOneRowWhateverTheForm(t *testing.T) {
	db := migrated(t, "canon_events")
	ctx := context.Background()
	store := repository.NewCustomerSinceStore(db, testKeys)
	late := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	early := time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)

	require.NoError(t, store.RecordCustomerSince(ctx, upperID, late))
	require.NoError(t, store.RecordCustomerSince(ctx, lowerID, early))

	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM credit_history`))
	rows := historyOf(t, db, lowerID)
	require.Len(t, rows, 1)
	assert.True(t, early.Equal(*rows[0].CustomerSince))
}

// The reviewer's reproduction: an exemption and a history row written for an upper-case id are
// erased by an erase sent with the lower-case id, and the other way round.
func TestCanonical_EraseFindsWhatWasWrittenUnderAnotherForm(t *testing.T) {
	for _, tc := range []struct{ name, written, erased string }{
		{"written upper, erased lower", upperID, lowerID},
		{"written lower, erased upper", lowerID, upperID},
		{"written upper, erased braced", upperID, "{" + lowerID + "}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := migrated(t, "canon_erase_"+map[string]string{
				"written upper, erased lower": "ul", "written lower, erased upper": "lu", "written upper, erased braced": "ub"}[tc.name])
			ctx := context.Background()
			require.NoError(t, repository.NewCustomerSinceStore(db, testKeys).RecordCustomerSince(ctx, tc.written, time.Now().Add(-time.Hour)))
			_, err := repository.NewExemptionStore(db, testKeys).Create(ctx, "op-1", domain.Exemption{
				CustomerID: tc.written, Currency: "ALL", Reason: "friend of Jane Doe", GrantedBy: "op-1", ValidFrom: time.Now().Add(-time.Hour),
			})
			require.NoError(t, err)

			res, err := repository.NewErasureStore(db, testKeys).EraseCustomer(ctx, tc.erased)

			require.NoError(t, err)
			assert.EqualValues(t, 1, res.Exemptions)
			assert.EqualValues(t, 1, res.HistoryDeleted)
			assert.Zero(t, count(t, db, `SELECT count(*) FROM credit_exemptions`))
			assert.Zero(t, count(t, db, `SELECT count(*) FROM credit_history`))
			assert.True(t, ledgered(t, db, lowerID))
			assert.Zero(t, auditMentionsFold(t, db, lowerID), "no audit copy names the customer, in any case")
			assert.Zero(t, auditMentionsFold(t, db, "Jane Doe"))
		})
	}
}

// The late-write guard sees the ledger whatever the form of the id the late write carries.
func TestCanonical_LateWritesAfterTheEraseWriteNothing(t *testing.T) {
	db := migrated(t, "canon_late")
	ctx := context.Background()
	_, err := repository.NewErasureStore(db, testKeys).EraseCustomer(ctx, lowerID)
	require.NoError(t, err)

	require.NoError(t, repository.NewCustomerSinceStore(db, testKeys).RecordCustomerSince(ctx, upperID, time.Now()))
	_, err = repository.NewExemptionStore(db, testKeys).Create(ctx, "op-1", domain.Exemption{
		CustomerID: upperID, Currency: "ALL", Reason: "r", GrantedBy: "op-1", ValidFrom: time.Now(),
	})

	assert.ErrorIs(t, err, domain.ErrCustomerErased)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM credit_history`))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM credit_exemptions`))
}

// A kept row is restricted under the canonical id and the retention job deletes and redacts it.
func TestCanonical_RetentionOfARowKeptForAnUpperCaseId(t *testing.T) {
	db := migrated(t, "canon_retention")
	ctx := context.Background()
	require.NoError(t, repository.NewCustomerSinceStore(db, testKeys).RecordCustomerSince(ctx, upperID, time.Now().Add(-time.Hour)))
	require.NoError(t, db.Exec(`UPDATE credit_history SET arrears_amount = 50 WHERE customer_id = ?`, lowerID).Error)
	store := repository.NewErasureStore(db, testKeys)
	res, err := store.EraseCustomer(ctx, upperID)
	require.NoError(t, err)
	assert.True(t, res.Retained())
	require.Len(t, historyOf(t, db, lowerID), 1)
	setRequested(t, db, lowerID, "25 months")

	n, err := store.PurgeRestricted(ctx, 24)

	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	assert.Empty(t, historyOf(t, db, lowerID))
	assert.Zero(t, auditMentionsFold(t, db, lowerID))
}

// Two replicas run the retention job at the same time: the second DELETE waits for the row locks of
// the first and then finds the rows gone, so each row is deleted and redacted once and neither run
// fails.
func TestPurgeRestricted_ConcurrentReplicasDeleteEachRowOnce(t *testing.T) {
	db := migrated(t, "purge_concurrent")
	ctx := context.Background()
	store := repository.NewErasureStore(db, testKeys)
	const rows = 20
	for i := 0; i < rows; i++ {
		id := "gone-" + time.Now().Add(time.Duration(i)).Format("150405.000000000")
		seedHistory(t, db, id, 0, 1)
		_, err := store.EraseCustomer(ctx, id)
		require.NoError(t, err)
		require.NoError(t, db.Exec(`UPDATE credit_history SET arrears_amount = 0 WHERE customer_id = ?`, id).Error)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	total := int64(0)
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := repository.NewErasureStore(db, testKeys).PurgeRestricted(ctx, 24)
			assert.NoError(t, err)
			mu.Lock()
			total += n
			mu.Unlock()
		}()
	}
	wg.Wait()

	assert.EqualValues(t, rows, total)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM credit_history`))
	assert.Zero(t, auditMentionsFold(t, db, "gone-"))
}

// --- migration 000007 ---

func TestMigration000007_NormalisesExistingRowsAndTheirAuditCopies(t *testing.T) {
	db, m := freshDB(t, "canon_migration")
	require.NoError(t, m.Migrate(6))
	const (
		braced = "{0A1B2C3D-0000-4000-8000-ABCDEF012346}"
		urn    = "URN:UUID:0A1B2C3D-0000-4000-8000-ABCDEF012347"
		plain  = "0A1B2C3D0000400080ABCDEF01234500"
	)
	// Exemptions: one per form, plus a non-uuid id that keeps its case.
	for _, id := range []string{upperID, braced, urn, plain, "Customer-ABC", "  padded-id  "} {
		require.NoError(t, db.Exec(`INSERT INTO credit_exemptions (customer_id, reason, granted_by) VALUES (?, 'friend of Jane Doe', 'op-1')`, id).Error)
	}
	// History: a collision (two forms of one customer) and singles.
	require.NoError(t, db.Exec(`INSERT INTO credit_history (customer_id, customer_since, defaults_last_24_months, arrears_amount, created_at, updated_at)
		VALUES (?, '2022-01-01Z', 1, 10, '2020-01-01Z', '2020-06-01Z')`, upperID).Error)
	require.NoError(t, db.Exec(`INSERT INTO credit_history (customer_id, customer_since, defaults_last_24_months, arrears_amount, created_at, updated_at)
		VALUES (?, '2021-01-01Z', 3, 5, '2020-02-01Z', '2021-06-01Z')`, lowerID).Error)
	require.NoError(t, db.Exec(`INSERT INTO credit_history (customer_id, customer_since) VALUES (?, '2021-01-01Z')`, braced).Error)
	require.NoError(t, db.Exec(`INSERT INTO credit_history (customer_id, customer_since) VALUES ('Mixed-Case', '2021-01-01Z')`).Error)
	// A collision where one row is restricted: the merge keeps it restricted, from the earliest request.
	const restrictedUpper, restrictedLower = "0A1B2C3D-0000-4000-8000-ABCDEF0123FF", "0a1b2c3d-0000-4000-8000-abcdef0123ff"
	require.NoError(t, db.Exec(`INSERT INTO credit_history (customer_id, arrears_amount, erasure_requested_at) VALUES (?, 7, '2024-03-01Z')`, restrictedUpper).Error)
	require.NoError(t, db.Exec(`INSERT INTO credit_history (customer_id, customer_since, erasure_requested_at) VALUES (?, '2020-01-01Z', '2024-01-01Z')`, restrictedLower).Error)
	auditBefore := count(t, db, `SELECT count(*) FROM audit.logged_actions`)

	require.NoError(t, m.Up())

	// Exemptions: renamed, none lost.
	assert.EqualValues(t, 6, count(t, db, `SELECT count(*) FROM credit_exemptions`))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM credit_exemptions WHERE customer_id = ?`, lowerID))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM credit_exemptions WHERE customer_id = '0a1b2c3d-0000-4000-8000-abcdef012346'`))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM credit_exemptions WHERE customer_id = '0a1b2c3d-0000-4000-8000-abcdef012347'`))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM credit_exemptions WHERE customer_id = '0a1b2c3d-0000-4000-80ab-cdef01234500'`))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM credit_exemptions WHERE customer_id = 'Customer-ABC'`), "a non-uuid id keeps its case")
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM credit_exemptions WHERE customer_id = 'padded-id'`), "and is trimmed")
	// History: the collision is merged to the most restrictive facts.
	merged := historyOf(t, db, lowerID)
	require.Len(t, merged, 1)
	assert.Equal(t, 3, merged[0].DefaultsLast24Months)
	assert.InDelta(t, 10, merged[0].ArrearsAmount, 0.001)
	assert.True(t, time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC).Equal(*merged[0].CustomerSince), "the earliest date")
	assert.Nil(t, merged[0].ErasureRequestedAt)
	assert.Len(t, historyOf(t, db, "0a1b2c3d-0000-4000-8000-abcdef012346"), 1)
	assert.Len(t, historyOf(t, db, "Mixed-Case"), 1)
	restricted := historyOf(t, db, restrictedLower)
	require.Len(t, restricted, 1)
	assert.Nil(t, restricted[0].CustomerSince, "a restricted row has no tenure date")
	assert.InDelta(t, 7, restricted[0].ArrearsAmount, 0.001)
	require.NotNil(t, restricted[0].ErasureRequestedAt)
	assert.True(t, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).Equal(*restricted[0].ErasureRequestedAt), "the earliest request: the retention clock is not restarted")
	assert.EqualValues(t, 4, count(t, db, `SELECT count(*) FROM credit_history`))
	// The migration itself audits nothing, and the audit copies carry the canonical id only.
	assert.Equal(t, auditBefore, count(t, db, `SELECT count(*) FROM audit.logged_actions`))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE original_data ->> 'customer_id' = ? OR new_data ->> 'customer_id' = ?`, upperID, upperID))
	assert.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data ->> 'customer_id' = ?`, lowerID))
	assert.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data ->> 'customer_id' = 'Customer-ABC'`))
	// Triggers are back on: a write after the migration is audited.
	require.NoError(t, db.Exec(`INSERT INTO credit_history (customer_id) VALUES ('after')`).Error)
	assert.EqualValues(t, auditBefore+1, count(t, db, `SELECT count(*) FROM audit.logged_actions`))
	require.NoError(t, db.Exec(`INSERT INTO credit_exemptions (customer_id, reason, granted_by) VALUES ('after', 'r', 'op')`).Error)
	assert.EqualValues(t, auditBefore+2, count(t, db, `SELECT count(*) FROM audit.logged_actions`))

	// An erase by the lower-case id now redacts every copy of what was written under the upper-case one.
	_, err := repository.NewErasureStore(db, testKeys).EraseCustomer(context.Background(), lowerID)
	require.NoError(t, err)
	assert.Zero(t, auditMentionsFold(t, db, lowerID))
	assert.EqualValues(t, 5, auditMentionsFold(t, db, "Jane Doe"), "the other customers' exemptions keep their audit copies")
}

// The migration walks down and up again, and a second run changes nothing.
func TestMigration000007_IsIdempotentAndWalksDown(t *testing.T) {
	db, m := freshDB(t, "canon_migration_idem")
	require.NoError(t, m.Up())
	seedHistory(t, db, lowerID, 1, 1)
	require.NoError(t, m.Migrate(12)) // 000013 to 000016: the audit redaction indexes and the indexed function
	require.NoError(t, m.Steps(-1))   // 000012: the ledger outcome column
	require.NoError(t, m.Steps(-1))   // 000011: the actor pseudonymisation
	require.NoError(t, m.Steps(-1))   // 000010: the (text)-signature lookup, back to the name-only one
	require.NoError(t, m.Steps(-1))   // 000009: the catalog-derived pin, back to pg_catalog, pg_temp and public.
	require.NoError(t, m.Steps(-1))   // 000008: the stricter function, back to the previous one
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM pg_proc WHERE proname = 'canonical_customer_id'`))
	require.NoError(t, m.Steps(-1))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM pg_trigger WHERE tgname = 'a_canonical_customer_id'`), "down drops the safety net")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM pg_proc WHERE proname IN ('canonical_customer_id', 'canonicalise_customer_id')`))
	require.NoError(t, m.Up())
	assert.EqualValues(t, 2, count(t, db, `SELECT count(*) FROM pg_trigger WHERE tgname = 'a_canonical_customer_id'`))
	assert.Len(t, historyOf(t, db, lowerID), 1)
}

// Migration 000009: the trigger function runs with the search_path pinned to pg_catalog, the schema of
// canonical_customer_id and pg_temp, so a same-named function in a schema the session puts first is
// not called (it would store a marker instead of the canonical id). The assertion is behavioural only
// (no pin text, no proconfig scan), so removing the pin fails it on its own: the insert stores the marker.
func TestMigration000009_TriggerIgnoresAHostileSearchPath(t *testing.T) {
	db := migrated(t, "canon_hostile_path")
	require.NoError(t, db.Exec(`CREATE SCHEMA hostile`).Error)
	require.NoError(t, db.Exec(`CREATE FUNCTION hostile.canonical_customer_id(id text) RETURNS text LANGUAGE sql AS $$ SELECT 'hijacked' $$`).Error)

	sqlDB, err := db.DB()
	require.NoError(t, err)
	conn, err := sqlDB.Conn(t.Context())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(t.Context(), `SET search_path = hostile, public`)
	require.NoError(t, err)
	for _, table := range []string{"credit_history", "credit_exemptions"} {
		var stored string
		var q string
		if table == "credit_history" {
			q = `INSERT INTO credit_history (customer_id) VALUES ($1) RETURNING customer_id`
		} else {
			q = `INSERT INTO credit_exemptions (customer_id, currency, reason, granted_by, valid_from) VALUES ($1, 'ALL', 'r', 'op-1', now()) RETURNING customer_id`
		}
		require.NoError(t, conn.QueryRowContext(t.Context(), q, upperID).Scan(&stored), table)
		assert.Equal(t, lowerID, stored, "%s: the trigger called the real function, not the one first on the path", table)
	}
}

// Migration 000009 in a deployment whose application schema is not public. 000007's function called the
// hard-coded public.canonical_customer_id, which does not exist there, so every insert failed; 000009
// reads the schema of canonical_customer_id from the catalog and pins it. The migrations run on a
// connection whose search_path is a fresh schema "app", and both tables are then written, also under a
// hostile session search_path (a same-named function first on it must not be called).
func TestMigration000009_NonPublicApplicationSchema(t *testing.T) {
	const name = "canon_app_schema"
	base := strings.TrimSpace(dbURL)
	admin := openGorm(t, base)
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	t.Cleanup(func() { _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error })
	u, err := url.Parse(base)
	require.NoError(t, err)
	u.Path = "/" + name
	plain := openGorm(t, u.String())
	require.NoError(t, plain.Exec(`CREATE SCHEMA app`).Error)
	require.NoError(t, plain.Exec(`CREATE SCHEMA hostile`).Error)
	require.NoError(t, plain.Exec(`CREATE FUNCTION hostile.canonical_customer_id(id text) RETURNS text LANGUAGE sql AS $$ SELECT 'hijacked' $$`).Error)

	q := u.Query()
	q.Set("search_path", "app")
	u.RawQuery = q.Encode()
	m, err := migrate.New(migrationsDir, u.String())
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Up())

	assert.Zero(t, count(t, plain, `SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE p.proname = 'canonical_customer_id' AND n.nspname = 'public'`), "the migrations really ran outside public")
	assert.EqualValues(t, 1, count(t, plain, `SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE p.proname = 'canonical_customer_id' AND n.nspname = 'app'`))

	sqlDB, err := plain.DB()
	require.NoError(t, err)
	for _, path := range []string{"app", "hostile, app"} {
		conn, err := sqlDB.Conn(t.Context())
		require.NoError(t, err)
		_, err = conn.ExecContext(t.Context(), `SET search_path = `+path)
		require.NoError(t, err)
		for table, ins := range map[string]string{
			"credit_history":    `INSERT INTO app.credit_history (customer_id) VALUES ($1) RETURNING customer_id`,
			"credit_exemptions": `INSERT INTO app.credit_exemptions (customer_id, currency, reason, granted_by, valid_from) VALUES ($1, 'ALL', 'r', 'op-1', now()) RETURNING customer_id`,
		} {
			var stored string
			require.NoError(t, conn.QueryRowContext(t.Context(), ins, upperID).Scan(&stored), "%s under %q", table, path)
			assert.Equal(t, lowerID, stored, "%s under %q", table, path)
			_, err = conn.ExecContext(t.Context(), `DELETE FROM app.`+table)
			require.NoError(t, err)
		}
		require.NoError(t, conn.Close())
	}
}

// Migration 000010: the lookup resolves the (text) signature only. An overload with another signature in a
// schema on the search_path (created before 000007, so it is the older row in the catalog) is not taken
// for canonical_customer_id(text): the trigger still works afterwards.
func TestMigration000010_IgnoresAnOverloadInAnotherSchema(t *testing.T) {
	const name = "canon_overload"
	base := strings.TrimSpace(dbURL)
	admin := openGorm(t, base)
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	t.Cleanup(func() { _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error })
	u, err := url.Parse(base)
	require.NoError(t, err)
	u.Path = "/" + name
	plain := openGorm(t, u.String())
	require.NoError(t, plain.Exec(`CREATE SCHEMA other`).Error)
	require.NoError(t, plain.Exec(`CREATE FUNCTION other.canonical_customer_id(id integer) RETURNS integer LANGUAGE sql AS $$ SELECT id $$`).Error)

	q := u.Query()
	q.Set("search_path", "public,other")
	u.RawQuery = q.Encode()
	m, err := migrate.New(migrationsDir, u.String())
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Up())

	var stored string
	require.NoError(t, plain.Raw(`INSERT INTO credit_history (customer_id) VALUES (?) RETURNING customer_id`, upperID).Scan(&stored).Error)
	assert.Equal(t, lowerID, stored, "the trigger resolved the text function, not the integer overload")
}

// Migration 000010 names what is wrong when canonical_customer_id(text) is not visible.
func TestMigration000010_MissingFunctionIsAClearError(t *testing.T) {
	db, m := freshDB(t, "canon_missing_fn")
	require.NoError(t, m.Migrate(9))
	require.NoError(t, db.Exec(`DROP FUNCTION canonical_customer_id(text) CASCADE`).Error)
	err := m.Up()
	require.Error(t, err)
	// golang-migrate echoes the migration source in its error, and the source contains the RAISE
	// text, so match only the server-side part ("(details: pq: <message> (<sqlstate>))"): it is
	// there only when the database really raised it.
	_, serverSide, found := strings.Cut(err.Error(), "(details: pq: ")
	require.True(t, found, "error carries no server-side detail: %v", err)
	assert.Contains(t, serverSide, "canonical_customer_id(text) is not visible on the search_path")
	assert.Contains(t, serverSide, "(P0001)")
}
