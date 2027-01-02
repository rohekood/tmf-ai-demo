package repository_test

import (
	neturl "net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/customer-engagement/internal/adapter/repository"
	"tmf/services/customer-engagement/internal/core/domain"
)

const (
	canonUpper = "0A1B2C3D-0000-4000-8000-ABCDEF012345"
	canonLower = "0a1b2c3d-0000-4000-8000-abcdef012345"
)

// canonicalForms are the spellings of one customer id, the stricter forms included.
func canonicalForms() []string {
	hex := strings.ReplaceAll(canonUpper, "-", "")
	return []string{canonUpper, canonLower, "{" + canonUpper + "}", "urn:uuid:" + canonUpper, "URN:UUID:" + canonLower, hex, strings.ToLower(hex), "  " + canonUpper + "\t"}
}

func scalar(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
	return n
}

// The SQL canonical_customer_id, which the trigger applies to every write, agrees with
// domain.CanonicalCustomerID on every input, so the stored id and the claim meet in one form.
func TestCanonicalCustomerID_SQLAgreesWithGo(t *testing.T) {
	db := newDB(t)
	inputs := append(canonicalForms(), "", " ", "Cust-1", "  cust-1  ", "x"+canonUpper+"y", "["+canonUpper+"]", "{"+canonUpper, canonUpper+"}",
		"urn:uuid:", "uuid:"+canonUpper, canonUpper[:35], strings.ReplaceAll(canonUpper, "-", "")+"0", "\u00a0"+canonUpper+"\u3000", "é"+canonUpper)
	for _, in := range inputs {
		var got string
		require.NoError(t, db.Raw(`SELECT canonical_customer_id(?)`, in).Scan(&got).Error, "%q", in)
		assert.Equal(t, domain.CanonicalCustomerID(in), got, "input %q", in)
	}
}

// Raw SQL, as a pod of the previous release, a seed script or a person writes it, lands in the
// canonical form on every table that holds a customer (insert, and update of the column).
func TestCanonicalTrigger_RawWritesAreCanonical(t *testing.T) {
	db := newDB(t)
	forms := canonicalForms()
	for _, form := range forms {
		require.NoError(t, db.Exec(`INSERT INTO communication_messages (id, type, channel_type, state, subject, content, customer_id, order_id, created_at)
			VALUES (?, 'OrderCreated', 'log', 'initial', 's', 'c', ?, ?, now())`, uuid.NewString(), form, uuid.NewString()).Error)
		require.NoError(t, db.Exec(`INSERT INTO loyalty_accruals (id, customer_id, order_id, points, basis, created_at) VALUES (?, ?, ?, 1, 1, now())`,
			uuid.NewString(), form, uuid.NewString()).Error)
		require.NoError(t, db.Exec(`INSERT INTO loyalty_transactions (id, customer_id, type, points, remaining, order_id, created_at)
			VALUES (?, ?, 'accrual', 1, 1, ?, now())`, uuid.NewString(), form, uuid.NewString()).Error)
		require.NoError(t, db.Exec(`INSERT INTO dead_lettered_completions (order_id, customer_id, reason, dead_lettered_at) VALUES (?, ?, 'other', now())`,
			uuid.NewString(), form).Error)
	}
	n := int64(len(forms))
	for _, table := range []string{"communication_messages", "loyalty_accruals", "loyalty_transactions", "dead_lettered_completions"} {
		assert.Equal(t, n, scalar(t, db, `SELECT count(*) FROM `+table+` WHERE customer_id = ?`, canonLower), table)
	}

	// An update of the column is canonicalised too.
	for _, table := range []string{"communication_messages", "loyalty_accruals", "loyalty_transactions", "dead_lettered_completions"} {
		require.NoError(t, db.Exec(`UPDATE `+table+` SET customer_id = ?`, "{"+canonUpper+"}").Error)
		assert.Equal(t, n, scalar(t, db, `SELECT count(*) FROM `+table+` WHERE customer_id = ?`, canonLower), table+" after an update")
	}

	// An upsert of an old pod, in another spelling, merges into the canonical account.
	for _, form := range forms {
		require.NoError(t, db.Exec(`INSERT INTO loyalty_accounts (id, customer_id, balance) VALUES (?, ?, 1)
			ON CONFLICT (customer_id) DO UPDATE SET balance = loyalty_accounts.balance + 1`, uuid.NewString(), form).Error)
	}
	assert.EqualValues(t, n, scalar(t, db, `SELECT balance FROM loyalty_accounts WHERE customer_id = ?`, canonLower))
	assert.EqualValues(t, 1, scalar(t, db, `SELECT count(*) FROM loyalty_accounts`))

	// An update of the column is canonicalised too, and the audit copy holds the canonical id.
	require.NoError(t, db.Exec(`UPDATE loyalty_accounts SET customer_id = ?`, "{"+canonUpper+"}").Error)
	assert.EqualValues(t, 1, scalar(t, db, `SELECT count(*) FROM loyalty_accounts WHERE customer_id = ?`, canonLower))
	assert.Zero(t, scalar(t, db, `SELECT count(*) FROM audit.logged_actions
		WHERE new_data ->> 'customer_id' = ? OR original_data ->> 'customer_id' = ?`, "{"+canonUpper+"}", "{"+canonUpper+"}"))
}

// Migration 000008 rewrites what the previous release stored (rows and audit copies), merges the
// accounts that differ only in spelling, and leaves a canonical database as it is.
func TestMigration_CanonicalisesStoredCustomerIDs(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Steps(url, 7))
	db := openDB(t, url)
	const other = "Cust-1"
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	order := func() string { return uuid.NewString() }

	require.NoError(t, db.Exec(`INSERT INTO communication_messages (id, type, channel_type, state, subject, content, customer_id, order_id, created_at)
		VALUES (?, 'OrderCreated', 'log', 'initial', 's', 'c', ?, ?, ?), (?, 'OrderCreated', 'log', 'initial', 's', 'c', ?, ?, ?)`,
		uuid.NewString(), "{"+canonUpper+"}", order(), t0, uuid.NewString(), other, order(), t0).Error)
	require.NoError(t, db.Exec(`INSERT INTO loyalty_accruals (id, customer_id, order_id, points, basis, created_at) VALUES (?, ?, ?, 1, 1, ?)`,
		uuid.NewString(), canonUpper, order(), t0).Error)
	require.NoError(t, db.Exec(`INSERT INTO loyalty_transactions (id, customer_id, type, points, remaining, order_id, created_at) VALUES (?, ?, 'accrual', 5, 5, ?, ?)`,
		uuid.NewString(), "urn:uuid:"+canonUpper, order(), t0).Error)
	require.NoError(t, db.Exec(`INSERT INTO dead_lettered_completions (order_id, customer_id, reason, dead_lettered_at) VALUES (?, ?, 'other', ?)`,
		order(), strings.ReplaceAll(canonUpper, "-", ""), t0).Error)
	early, late := uuid.NewString(), uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO loyalty_accounts (id, customer_id, balance, created_at, updated_at) VALUES
		(?, ?, 3, ?, ?), (?, ?, 4, ?, ?), (?, ?, 9, ?, ?)`,
		late, canonUpper, t0.Add(time.Hour), t0.Add(3*time.Hour), early, canonLower, t0, t0.Add(2*time.Hour), uuid.NewString(), other, t0, t0).Error)

	require.NoError(t, repository.Migrate(url))

	for _, table := range []string{"communication_messages", "loyalty_accruals", "loyalty_transactions", "dead_lettered_completions"} {
		assert.EqualValues(t, 1, scalar(t, db, `SELECT count(*) FROM `+table+` WHERE customer_id = ?`, canonLower), table)
		assert.Zero(t, scalar(t, db, `SELECT count(*) FROM audit.logged_actions
			WHERE table_name = ?
			  AND ((canonical_customer_id(new_data ->> 'customer_id') <> new_data ->> 'customer_id' AND canonical_customer_id(new_data ->> 'customer_id') ~ '^[0-9a-f]{8}-')
			    OR (canonical_customer_id(original_data ->> 'customer_id') <> original_data ->> 'customer_id' AND canonical_customer_id(original_data ->> 'customer_id') ~ '^[0-9a-f]{8}-'))`, table),
			table+" audit copies")
	}
	assert.EqualValues(t, 1, scalar(t, db, `SELECT count(*) FROM communication_messages WHERE customer_id = ?`, other), "a non-uuid id is kept")
	assert.EqualValues(t, 2, scalar(t, db, `SELECT count(*) FROM loyalty_accounts`))
	var merged struct {
		ID        string
		Balance   int64
		CreatedAt time.Time
		UpdatedAt time.Time
	}
	require.NoError(t, db.Raw(`SELECT id, balance, created_at, updated_at FROM loyalty_accounts WHERE customer_id = ?`, canonLower).Scan(&merged).Error)
	assert.Equal(t, early, merged.ID, "the earliest account's id survives")
	assert.EqualValues(t, 7, merged.Balance)
	assert.True(t, merged.CreatedAt.Equal(t0))
	assert.True(t, merged.UpdatedAt.Equal(t0.Add(3*time.Hour)))
	assert.EqualValues(t, 1, scalar(t, db, `SELECT count(*) FROM loyalty_accounts WHERE customer_id = ?`, other))
}

// A redemption reference under two spellings of one customer cannot be merged: the migration fails
// instead of dropping one, and applies nothing.
func TestMigration_RefusesADuplicateRedemptionReference(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Steps(url, 7))
	db := openDB(t, url)
	for _, form := range []string{canonUpper, canonLower} {
		require.NoError(t, db.Exec(`INSERT INTO loyalty_transactions (id, customer_id, type, points, remaining, reference, created_at)
			VALUES (?, ?, 'redemption', -5, 0, 'ref-1', now())`, uuid.NewString(), form).Error)
	}
	err := repository.Migrate(url)
	require.Error(t, err)
	// golang-migrate echoes the whole SQL file into the error, so match text only the guard's runtime
	// message can produce (the file has "%" where the count is), and rule out the unique key failing instead.
	assert.ErrorContains(t, err, "1 redemption reference(s) of loyalty_transactions exist under two spellings")
	assert.NotContains(t, err.Error(), "duplicate key")
	assert.EqualValues(t, 1, scalar(t, db, `SELECT count(*) FROM loyalty_transactions WHERE customer_id = ?`, canonUpper), "nothing was rewritten")
}

// Migration 000009: the trigger function runs with the search_path pinned to pg_catalog, the schema of
// canonical_customer_id and pg_temp, so a same-named function in a schema the session puts first is
// not called. The hostile function would store a marker instead of the canonical id.
func TestMigration000009_TriggerIgnoresAHostileSearchPath(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	require.NoError(t, db.Exec(`CREATE SCHEMA hostile`).Error)
	require.NoError(t, db.Exec(`CREATE FUNCTION hostile.canonical_customer_id(id text) RETURNS text LANGUAGE sql AS $$ SELECT 'hijacked' $$`).Error)
	var cfg []string
	require.NoError(t, db.Raw(`SELECT proconfig FROM pg_proc WHERE proname = 'canonicalise_customer_id'`).Scan(&cfg).Error)
	assert.Contains(t, strings.Join(cfg, ","), "search_path=pg_catalog, public, pg_temp")

	sqlDB, err := db.DB()
	require.NoError(t, err)
	conn, err := sqlDB.Conn(t.Context())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(t.Context(), `SET search_path = hostile, public`)
	require.NoError(t, err)
	id := uuid.NewString()
	_, err = conn.ExecContext(t.Context(), `INSERT INTO loyalty_accounts (id, customer_id, balance) VALUES ($1, $2, 1)`, id, canonUpper)
	require.NoError(t, err)

	var stored string
	require.NoError(t, conn.QueryRowContext(t.Context(), `SELECT customer_id FROM public.loyalty_accounts WHERE id = $1`, id).Scan(&stored))
	assert.Equal(t, canonLower, stored, "the trigger called the real function, not the one first on the path")
}

// Migration 000011: the lookup resolves the (text) signature only. An overload with another signature in a
// schema on the search_path (created before 000008, so it is the older row in the catalog) is not taken
// for canonical_customer_id(text): the trigger still works afterwards.
func TestMigration000011_IgnoresAnOverloadInAnotherSchema(t *testing.T) {
	plainURL := newDatabaseURL(t)
	plain := openDB(t, plainURL)
	require.NoError(t, plain.Exec(`CREATE SCHEMA other`).Error)
	require.NoError(t, plain.Exec(`CREATE FUNCTION other.canonical_customer_id(id integer) RETURNS integer LANGUAGE sql AS $$ SELECT id $$`).Error)

	u, err := neturl.Parse(plainURL)
	require.NoError(t, err)
	q := u.Query()
	q.Set("search_path", "public,other")
	u.RawQuery = q.Encode()
	require.NoError(t, repository.Migrate(u.String()))

	var stored string
	require.NoError(t, plain.Raw(`INSERT INTO loyalty_accounts (id, customer_id, balance) VALUES (?, ?, 1) RETURNING customer_id`,
		uuid.NewString(), canonUpper).Scan(&stored).Error)
	assert.Equal(t, canonLower, stored, "the trigger resolved the text function, not the integer overload")
}

// Migration 000011 names what is wrong when canonical_customer_id(text) is not visible.
func TestMigration000011_MissingFunctionIsAClearError(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Steps(url, 10))
	require.NoError(t, openDB(t, url).Exec(`DROP FUNCTION canonical_customer_id(text) CASCADE`).Error)
	err := repository.Migrate(url)
	require.Error(t, err)
	// golang-migrate echoes the migration source in its error, and the source contains the RAISE
	// text, so match only the server-side part ("(details: pq: <message> (<sqlstate>))"): it is
	// there only when the database really raised it.
	_, serverSide, found := strings.Cut(err.Error(), "(details: pq: ")
	require.True(t, found, "error carries no server-side detail: %v", err)
	assert.Contains(t, serverSide, "canonical_customer_id(text) is not visible on the search_path")
	assert.Contains(t, serverSide, "(P0001)")
}
