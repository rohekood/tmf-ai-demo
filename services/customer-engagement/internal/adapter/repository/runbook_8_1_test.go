package repository_test

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/services/customer-engagement/internal/adapter/repository"
)

// The runbook of docs/ARCHITECTURE.md section 8.1 (the fix script and the recovery block) is run here
// as written: the test reads the two sql blocks out of the document, so a change to the schema that
// breaks the runbook, or an edit of the runbook that breaks it, fails this test.

const (
	runbookDoc = "../../../docs/ARCHITECTURE.md"
	// The placeholder lot ids of the fix script.
	placeholderLot1 = "11111111-1111-1111-1111-111111111111"
	placeholderLot2 = "22222222-2222-2222-2222-222222222222"
)

// runbookBlocks returns the fenced sql blocks of section 8.1, dedented: the fix script and the recovery.
func runbookBlocks(t *testing.T) (fix, recovery string) {
	t.Helper()
	raw, err := os.ReadFile(runbookDoc)
	require.NoError(t, err)
	fix, recovery, err = selectRunbookBlocks(string(raw))
	require.NoError(t, err)
	return fix, recovery
}

// selectRunbookBlocks finds the two blocks by what they contain (the fix script ends in ":end_cmd;",
// the recovery rewinds schema_migrations), each exactly once, so a sql block added to the section for
// another purpose does not break it.
func selectRunbookBlocks(doc string) (fix, recovery string, err error) {
	start := strings.Index(doc, "### 8.1 ")
	if start < 0 {
		return "", "", fmt.Errorf("section 8.1 not found")
	}
	end := strings.Index(doc[start:], "\n## ")
	if end <= 0 {
		return "", "", fmt.Errorf("the end of section 8.1 not found")
	}
	var fixes, recoveries []string
	var cur []string
	indent, in := "", false
	for _, line := range strings.Split(doc[start:start+end], "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case !in && trimmed == "```sql":
			in, indent, cur = true, line[:len(line)-len(strings.TrimLeft(line, " "))], nil
		case in && trimmed == "```":
			in = false
			block := strings.Join(cur, "\n")
			if strings.Contains(block, ":end_cmd;") {
				fixes = append(fixes, block)
			}
			if strings.Contains(block, "schema_migrations") {
				recoveries = append(recoveries, block)
			}
		case in:
			cur = append(cur, strings.TrimPrefix(line, indent))
		}
	}
	if len(fixes) != 1 {
		return "", "", fmt.Errorf("section 8.1 must hold exactly one sql block containing \":end_cmd;\" (the fix script), found %d", len(fixes))
	}
	if len(recoveries) != 1 {
		return "", "", fmt.Errorf("section 8.1 must hold exactly one sql block containing \"schema_migrations\" (the recovery), found %d", len(recoveries))
	}
	return fixes[0], recoveries[0], nil
}

// psqlVars does what psql does with -v name=value: :'name' becomes a quoted literal and :name the text.
func psqlVars(sql string, quoted, raw map[string]string) string {
	for k, v := range quoted {
		sql = strings.ReplaceAll(sql, ":'"+k+"'", "'"+strings.ReplaceAll(v, "'", "''")+"'")
	}
	for k, v := range raw {
		sql = strings.ReplaceAll(sql, ":"+k, v)
	}
	return sql
}

// canonicalFunctionSQL is the CREATE OR REPLACE FUNCTION statement of migration 000008, as the runbook
// tells the operator to copy it.
func canonicalFunctionSQL(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("migrations/000008_canonical_customer_id.up.sql")
	require.NoError(t, err)
	sql := string(raw)
	start := strings.Index(sql, "CREATE OR REPLACE FUNCTION canonical_customer_id")
	require.GreaterOrEqual(t, start, 0)
	open := strings.Index(sql[start:], "$fn$")
	closing := strings.Index(sql[start+open+4:], "$fn$;")
	require.GreaterOrEqual(t, closing, 0)
	return sql[start : start+open+4+closing+5]
}

// runScript runs a multi-statement script in one session, as psql -f would, and leaves no open
// transaction behind when it fails (psql's session end rolls it back).
func runScript(t *testing.T, db *gorm.DB, script string) error {
	t.Helper()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	conn, err := sqlDB.Conn(t.Context())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(t.Context(), script)
	if err != nil {
		_, _ = conn.ExecContext(t.Context(), "ROLLBACK")
	}
	return err
}

type migrationRow struct {
	Version int64
	Dirty   bool
}

func schemaVersion(t *testing.T, db *gorm.DB) migrationRow {
	t.Helper()
	var rows []migrationRow
	require.NoError(t, db.Raw(`SELECT version, dirty FROM schema_migrations`).Scan(&rows).Error)
	require.Len(t, rows, 1)
	return rows[0]
}

// headVersion is the number of the last migration file.
func headVersion(t *testing.T) int64 {
	t.Helper()
	entries, err := os.ReadDir("migrations")
	require.NoError(t, err)
	var n int64
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".up.sql") {
			n++
		}
	}
	return n
}

// runbookEnv is a database at migration 7 holding the runbook's example: a redemption reference under two
// spellings of one customer, and the function the operator creates in the session.
type runbookEnv struct {
	url, dupID, lot1, lot2, otherLot string
	db                               *gorm.DB
	t0                               time.Time
}

func newRunbookEnv(t *testing.T) *runbookEnv {
	t.Helper()
	url := newDatabaseURL(t)
	require.NoError(t, repository.Steps(url, 7))
	e := &runbookEnv{url: url, db: openDB(t, url), t0: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		dupID: uuid.NewString(), lot1: uuid.NewString(), lot2: uuid.NewString(), otherLot: uuid.NewString()}
	t0, db := e.t0, e.db
	exp := t0.AddDate(0, 1, 0)
	// Lot 1 (20, 12 left) expires first, lot 2 (10, 8 left) never. The first redemption (-5) took 5 of
	// lot 1; the one the script removes (-5) took 3 of lot 1 and 2 of lot 2.
	require.NoError(t, db.Exec(`INSERT INTO loyalty_transactions (id, customer_id, type, points, remaining, order_id, expires_at, created_at) VALUES
		(?, ?, 'accrual', 20, 12, ?, ?, ?), (?, ?, 'accrual', 10, 8, ?, NULL, ?), (?, 'other', 'accrual', 5, 0, ?, NULL, ?)`,
		e.lot1, canonUpper, uuid.NewString(), exp, t0, e.lot2, canonLower, uuid.NewString(), t0.Add(time.Minute), e.otherLot, uuid.NewString(), t0).Error)
	require.NoError(t, db.Exec(`INSERT INTO loyalty_transactions (id, customer_id, type, points, remaining, reference, created_at) VALUES
		(?, ?, 'redemption', -5, 0, 'ref-1', ?), (?, ?, 'redemption', -5, 0, 'ref-1', ?)`,
		uuid.NewString(), canonUpper, t0.Add(time.Hour), e.dupID, canonLower, t0.Add(2*time.Hour)).Error)
	require.NoError(t, db.Exec(`INSERT INTO loyalty_accounts (id, customer_id, balance, created_at, updated_at) VALUES (?, ?, 15, ?, ?), (?, ?, 5, ?, ?)`,
		uuid.NewString(), canonUpper, t0, t0, uuid.NewString(), canonLower, t0.Add(time.Hour), t0.Add(time.Hour)).Error)

	// The failing path: 000008 refuses and leaves the database dirty at version 8.
	err := repository.Migrate(url)
	require.Error(t, err)
	require.ErrorContains(t, err, "1 redemption reference(s) of loyalty_transactions exist under two spellings")
	assert.Equal(t, migrationRow{Version: 8, Dirty: true}, schemaVersion(t, db))
	err = repository.Migrate(url)
	require.ErrorContains(t, err, "Dirty database version 8")

	// Step 1 of the runbook: create the function in the session, as the migration role.
	require.NoError(t, db.Exec(canonicalFunctionSQL(t)).Error)
	return e
}

// script returns the fix script with psql's variables substituted; pairs replaces the placeholder
// lots and points of the give_back list.
func (e *runbookEnv) script(t *testing.T, cust, dupID, endCmd string, pairs string) string {
	t.Helper()
	fix, _ := runbookBlocks(t)
	const placeholders = "INSERT INTO give_back VALUES ('" + placeholderLot1 + "', 3), ('" + placeholderLot2 + "', 2);"
	require.Contains(t, fix, placeholders, "the runbook's give_back placeholders changed: update this test")
	fix = strings.Replace(fix, placeholders, "INSERT INTO give_back VALUES "+pairs+";", 1)
	raw := map[string]string{}
	if endCmd != "" {
		raw["end_cmd"] = endCmd
	}
	return psqlVars(fix, map[string]string{"cust": cust, "dup_id": dupID}, raw)
}

func (e *runbookEnv) goodPairs() string {
	return fmt.Sprintf("('%s', 3), ('%s', 2)", e.lot1, e.lot2)
}

type runbookState struct {
	Redemptions, Remaining, Ledger, Balance, Accounts int64
}

func (e *runbookEnv) state(t *testing.T) (s runbookState) {
	t.Helper()
	s.Redemptions = scalar(t, e.db, `SELECT count(*) FROM loyalty_transactions WHERE type = 'redemption'`)
	s.Remaining = scalar(t, e.db, `SELECT coalesce(sum(remaining), 0) FROM loyalty_transactions WHERE customer_id <> 'other'`)
	s.Ledger = scalar(t, e.db, `SELECT coalesce(sum(points), 0) FROM loyalty_transactions WHERE customer_id <> 'other'`)
	s.Balance = scalar(t, e.db, `SELECT coalesce(sum(balance), 0) FROM loyalty_accounts`)
	s.Accounts = scalar(t, e.db, `SELECT count(*) FROM loyalty_accounts`)
	return s
}

// The whole runbook on the seeded example: the script rehearsed (nothing changes), run for real, the
// function dropped, the recovery block, and a restart that reaches head and merges the accounts.
func TestRunbook81_FixScriptAndRecovery(t *testing.T) {
	e := newRunbookEnv(t)
	before := runbookState{Redemptions: 2, Remaining: 20, Ledger: 20, Balance: 20, Accounts: 2}
	require.Equal(t, before, e.state(t))

	// Rehearsal: the script ends in the caller's end_cmd.
	require.NoError(t, runScript(t, e.db, e.script(t, canonUpper, e.dupID, "ROLLBACK", e.goodPairs())))
	assert.Equal(t, before, e.state(t), "a rehearsal changes nothing")

	// The real run. The customer is named in another spelling than either stored one.
	require.NoError(t, runScript(t, e.db, e.script(t, "{"+canonUpper+"}", e.dupID, "COMMIT", e.goodPairs())))
	assert.Equal(t, runbookState{Redemptions: 1, Remaining: 25, Ledger: 25, Balance: 25, Accounts: 2}, e.state(t))
	assert.EqualValues(t, 15, scalar(t, e.db, `SELECT remaining FROM loyalty_transactions WHERE id = ?`, e.lot1))
	assert.EqualValues(t, 10, scalar(t, e.db, `SELECT remaining FROM loyalty_transactions WHERE id = ?`, e.lot2))
	assert.EqualValues(t, 25, scalar(t, e.db, `SELECT balance FROM loyalty_accounts WHERE customer_id = ?`, canonUpper), "the earliest account takes the sum")
	assert.Zero(t, scalar(t, e.db, `SELECT balance FROM loyalty_accounts WHERE customer_id = ?`, canonLower))
	assert.Zero(t, scalar(t, e.db, `SELECT count(*) FROM (SELECT canonical_customer_id(customer_id), reference FROM loyalty_transactions
		WHERE reference IS NOT NULL GROUP BY 1, 2 HAVING count(*) > 1) d`), "the group query of step 1 is empty")

	// The dirty mark stays until the recovery, whatever was done to the rows.
	require.ErrorContains(t, repository.Migrate(e.url), "Dirty database version 8")
	require.NoError(t, e.db.Exec(`DROP FUNCTION canonical_customer_id(text)`).Error)
	_, recovery := runbookBlocks(t)
	require.NoError(t, runScript(t, e.db, recovery))
	assert.Equal(t, migrationRow{Version: 7}, schemaVersion(t, e.db))

	require.NoError(t, repository.Migrate(e.url))
	assert.Equal(t, migrationRow{Version: headVersion(t)}, schemaVersion(t, e.db))
	assert.Equal(t, runbookState{Redemptions: 1, Remaining: 25, Ledger: 25, Balance: 25, Accounts: 1}, e.state(t), "000008 merged the accounts into one holding the ledger sum")
	require.NoError(t, repository.Migrate(e.url), "a further start changes nothing")
}

// Every way the script can be wrong aborts and leaves the rows as they were.
func TestRunbook81_FixScriptRefusesWhatDoesNotAddUp(t *testing.T) {
	e := newRunbookEnv(t)
	before := e.state(t)
	// Lot 2 already forfeited by the expiry job: giving points back to it would leave them where the job
	// can no longer take them.
	forfeited := func(t *testing.T) {
		require.NoError(t, e.db.Exec(`INSERT INTO loyalty_transactions (id, customer_id, type, points, remaining, order_id, created_at)
			SELECT ?, customer_id, 'expiry', 0, 0, order_id, ? FROM loyalty_transactions WHERE id = ?`, uuid.NewString(), e.t0.AddDate(0, 0, 40), e.lot2).Error)
	}
	cases := []struct {
		name, cust, dup, endCmd, pairs, want string
		prepare                              func(*testing.T)
	}{
		{name: "pairs that do not sum to the removed points", cust: canonUpper, dup: e.dupID, endCmd: "COMMIT",
			pairs: fmt.Sprintf("('%s', 3), ('%s', 1)", e.lot1, e.lot2), want: "the lots got 4 points back, the removed redemption was 5"},
		{name: "a lot that would exceed its points", cust: canonUpper, dup: e.dupID, endCmd: "COMMIT",
			pairs: fmt.Sprintf("('%s', 1), ('%s', 4)", e.lot1, e.lot2), want: "gave back to 1 lot(s), expected 2"},
		{name: "a lot of another customer", cust: canonUpper, dup: e.dupID, endCmd: "COMMIT",
			pairs: fmt.Sprintf("('%s', 3), ('%s', 2)", e.lot1, e.otherLot), want: "gave back to 1 lot(s), expected 2"},
		{name: "a lot that does not exist", cust: canonUpper, dup: e.dupID, endCmd: "COMMIT",
			pairs: fmt.Sprintf("('%s', 3), ('%s', 2)", e.lot1, uuid.NewString()), want: "gave back to 1 lot(s), expected 2"},
		{name: "a lot already forfeited by an expiry row", cust: canonUpper, dup: e.dupID, endCmd: "COMMIT", prepare: forfeited,
			pairs: fmt.Sprintf("('%s', 3), ('%s', 2)", e.lot1, e.lot2), want: "already forfeited by an expiry row"},
		{name: "a redemption that is not the customer's", cust: "other", dup: e.dupID, endCmd: "COMMIT",
			pairs: fmt.Sprintf("('%s', 3), ('%s', 2)", e.lot1, e.lot2), want: "expected to remove exactly 1 redemption, removed 0"},
		{name: "a row that is not a redemption", cust: canonUpper, dup: e.lot1, endCmd: "COMMIT",
			pairs: fmt.Sprintf("('%s', 3), ('%s', 2)", e.lot1, e.lot2), want: "expected to remove exactly 1 redemption, removed 0"},
		{name: "a pair of 0 points", cust: canonUpper, dup: e.dupID, endCmd: "COMMIT",
			pairs: fmt.Sprintf("('%s', 5), ('%s', 0)", e.lot1, e.lot2), want: "violates check constraint"},
		{name: "a pair of negative points", cust: canonUpper, dup: e.dupID, endCmd: "COMMIT",
			pairs: fmt.Sprintf("('%s', 6), ('%s', -1)", e.lot1, e.lot2), want: "violates check constraint"},
		{name: "the same lot listed twice", cust: canonUpper, dup: e.dupID, endCmd: "COMMIT",
			pairs: fmt.Sprintf("('%s', 3), ('%s', 2)", e.lot1, e.lot1), want: "duplicate key value violates unique constraint"},
		{name: "end_cmd unset", cust: canonUpper, dup: e.dupID, endCmd: "",
			pairs: fmt.Sprintf("('%s', 3), ('%s', 2)", e.lot1, e.lot2), want: "syntax error"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.prepare != nil {
				c.prepare(t)
			}
			err := runScript(t, e.db, e.script(t, c.cust, c.dup, c.endCmd, c.pairs))
			require.Error(t, err)
			assert.ErrorContains(t, err, c.want)
			assert.Equal(t, before, e.state(t), "nothing changed")
		})
	}
}

// The recovery block rewinds only a database that is exactly at version 8, dirty.
func TestRunbook81_RecoveryRefusesAnyOtherState(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	_, recovery := runbookBlocks(t)
	head := migrationRow{Version: headVersion(t)}
	require.Equal(t, head, schemaVersion(t, db))

	err := runScript(t, db, recovery)
	require.Error(t, err)
	assert.ErrorContains(t, err, "not exactly version 8 dirty")
	assert.Equal(t, head, schemaVersion(t, db), "a database at head is not rewound")

	require.NoError(t, db.Exec(`UPDATE schema_migrations SET version = 8, dirty = false`).Error)
	require.Error(t, runScript(t, db, recovery))
	assert.Equal(t, migrationRow{Version: 8}, schemaVersion(t, db), "version 8 that is not dirty is not rewound")

	require.NoError(t, db.Exec(`UPDATE schema_migrations SET version = 9, dirty = true`).Error)
	require.Error(t, runScript(t, db, recovery))
	assert.Equal(t, migrationRow{Version: 9, Dirty: true}, schemaVersion(t, db), "dirty at another version is not rewound")

	require.NoError(t, db.Exec(`UPDATE schema_migrations SET version = 8, dirty = true`).Error)
	require.NoError(t, runScript(t, db, recovery))
	assert.Equal(t, migrationRow{Version: 7}, schemaVersion(t, db))
}

// The role case of the notes: a separate operator role creates the function, so 000008 (run as the
// migration role) cannot replace it (42501) and leaves the database dirty at 8; the operator drops it,
// the recovery block runs, and the next start reaches head.
func TestRunbook81_FunctionOfAnotherRoleFailsTheMigration(t *testing.T) {
	admin, err := gorm.Open(gormPostgres.Open(adminURL), &gorm.Config{})
	require.NoError(t, err)
	adminSQL, err := admin.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = adminSQL.Close() })
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	mig, op := "mig_"+suffix, "op_"+suffix
	// Registered before the database, so it runs after the database is dropped.
	t.Cleanup(func() {
		_ = admin.Exec("DROP ROLE IF EXISTS " + op).Error
		_ = admin.Exec("DROP ROLE IF EXISTS " + mig).Error
	})
	url := newDatabaseURL(t)
	dbName := url[strings.LastIndex(url, "/")+1 : strings.Index(url, "?")]
	require.NoError(t, admin.Exec("CREATE ROLE "+mig+" LOGIN PASSWORD 'pw'").Error)
	require.NoError(t, admin.Exec("CREATE ROLE "+op+" LOGIN PASSWORD 'pw'").Error)
	require.NoError(t, admin.Exec("ALTER DATABASE "+dbName+" OWNER TO "+mig).Error)
	su := openDB(t, url)
	require.NoError(t, su.Exec("ALTER SCHEMA public OWNER TO "+mig).Error)
	require.NoError(t, su.Exec("GRANT USAGE, CREATE ON SCHEMA public TO "+op).Error)
	migURL := strings.Replace(url, "postgres:password@", mig+":pw@", 1)
	opURL := strings.Replace(url, "postgres:password@", op+":pw@", 1)
	require.NotEqual(t, url, migURL)

	require.NoError(t, repository.Steps(migURL, 7))
	migDB, opDB := openDB(t, migURL), openDB(t, opURL)
	require.NoError(t, opDB.Exec(canonicalFunctionSQL(t)).Error, "the operator role creates the function")

	err = repository.Migrate(migURL)
	require.Error(t, err)
	assert.ErrorContains(t, err, "must be owner of function canonical_customer_id")
	assert.ErrorContains(t, err, "42501")
	assert.Equal(t, migrationRow{Version: 8, Dirty: true}, schemaVersion(t, migDB))
	require.ErrorContains(t, repository.Migrate(migURL), "Dirty database version 8", "a restart without the recovery fails at once")

	// The recovery, with the function still in the way, would only fail again; drop it as its owner.
	require.NoError(t, opDB.Exec(`DROP FUNCTION canonical_customer_id(text)`).Error)
	_, recovery := runbookBlocks(t)
	require.NoError(t, runScript(t, migDB, recovery))
	assert.Equal(t, migrationRow{Version: 7}, schemaVersion(t, migDB))

	require.NoError(t, repository.Migrate(migURL))
	assert.Equal(t, migrationRow{Version: headVersion(t)}, schemaVersion(t, migDB))
	var owner string
	require.NoError(t, migDB.Raw(`SELECT pg_get_userbyid(proowner) FROM pg_proc WHERE proname = 'canonical_customer_id'`).Scan(&owner).Error)
	assert.Equal(t, mig, owner, "the migration created the function again")
	require.NoError(t, repository.Migrate(migURL), "a further start changes nothing")
}

// The last check of the script (balance = ledger sum) fires: a test-only trigger skews every balance the
// script writes, so the script must abort with nothing committed.
func TestRunbook81_FixScriptRefusesABalanceThatIsNotTheLedgerSum(t *testing.T) {
	e := newRunbookEnv(t)
	before := e.state(t)
	require.NoError(t, e.db.Exec(`CREATE FUNCTION skew_balance() RETURNS trigger LANGUAGE plpgsql AS $f$
		BEGIN NEW.balance := NEW.balance + 1; RETURN NEW; END $f$`).Error)
	require.NoError(t, e.db.Exec(`CREATE TRIGGER skew_balance BEFORE UPDATE ON loyalty_accounts FOR EACH ROW EXECUTE FUNCTION skew_balance()`).Error)
	t.Cleanup(func() {
		_ = e.db.Exec(`DROP TRIGGER skew_balance ON loyalty_accounts`).Error
		_ = e.db.Exec(`DROP FUNCTION skew_balance()`).Error
	})

	err := runScript(t, e.db, e.script(t, canonUpper, e.dupID, "COMMIT", e.goodPairs()))
	require.Error(t, err)
	assert.ErrorContains(t, err, "balance 27 <> ledger sum 25")
	assert.Equal(t, before, e.state(t), "nothing committed")
}

// Step 3's guard: a customer with no account row at all. The script has nothing to recompute the balance
// into and aborts there, before the final check, with nothing committed.
func TestRunbook81_FixScriptRefusesACustomerWithoutAnAccountRow(t *testing.T) {
	e := newRunbookEnv(t)
	require.NoError(t, e.db.Exec(`DELETE FROM loyalty_accounts`).Error)
	before := e.state(t)
	require.Zero(t, before.Accounts)

	err := runScript(t, e.db, e.script(t, canonUpper, e.dupID, "COMMIT", e.goodPairs()))
	require.Error(t, err)
	assert.ErrorContains(t, err, "the customer has no loyalty account row to update")
	assert.Equal(t, before, e.state(t), "nothing committed")
}

// The sum(remaining) check of step 4. Once the pairs pass step 2 it can only fail when something else
// changes a lot's remaining inside the transaction (a concurrent writer, a trigger): a test-only trigger
// adds 1 to every accrual lot the script updates, so the script must abort with nothing committed.
func TestRunbook81_FixScriptRefusesARemainingThatIsNotWhatItShouldBe(t *testing.T) {
	e := newRunbookEnv(t)
	before := e.state(t)
	require.NoError(t, e.db.Exec(`CREATE FUNCTION skew_remaining() RETURNS trigger LANGUAGE plpgsql AS $f$
		BEGIN IF NEW.type = 'accrual' THEN NEW.remaining := NEW.remaining + 1; END IF; RETURN NEW; END $f$`).Error)
	require.NoError(t, e.db.Exec(`CREATE TRIGGER skew_remaining BEFORE UPDATE ON loyalty_transactions FOR EACH ROW EXECUTE FUNCTION skew_remaining()`).Error)
	t.Cleanup(func() {
		_ = e.db.Exec(`DROP TRIGGER skew_remaining ON loyalty_transactions`).Error
		_ = e.db.Exec(`DROP FUNCTION skew_remaining()`).Error
	})

	err := runScript(t, e.db, e.script(t, canonUpper, e.dupID, "COMMIT", e.goodPairs()))
	require.Error(t, err)
	assert.ErrorContains(t, err, "sum(remaining) 27 <> expected 25")
	assert.Equal(t, before, e.state(t), "nothing committed")
}

// The accrual guard of step 2 (l.type = 'accrual') is a second line behind the table's own
// constraints, which already keep a non-accrual row from holding points to give back. With those
// two constraints dropped in the test database, a listed row that is not an accrual must still
// abort the script.
func TestRunbook81_FixScriptGivesNothingBackToARowThatIsNotAnAccrual(t *testing.T) {
	e := newRunbookEnv(t)
	require.NoError(t, e.db.Exec(`ALTER TABLE loyalty_transactions DROP CONSTRAINT loyalty_transactions_sign, DROP CONSTRAINT loyalty_transactions_lot`).Error)
	notLot := uuid.NewString()
	require.NoError(t, e.db.Exec(`INSERT INTO loyalty_transactions (id, customer_id, type, points, remaining, order_id, created_at)
		VALUES (?, ?, 'reversal', 10, 0, ?, ?)`, notLot, canonUpper, uuid.NewString(), e.t0).Error)
	before := e.state(t)

	err := runScript(t, e.db, e.script(t, canonUpper, e.dupID, "COMMIT", fmt.Sprintf("('%s', 3), ('%s', 2)", e.lot1, notLot)))
	require.Error(t, err)
	assert.ErrorContains(t, err, "gave back to 1 lot(s), expected 2")
	assert.Equal(t, before, e.state(t), "nothing committed")
}

// The runbook's blocks are found by content: a sql block added to section 8.1 for another purpose
// (anywhere, before, between or after) changes neither of them, and a missing or duplicated one is
// reported by what it lacks.
func TestRunbookBlocks_AreFoundByContentNotPosition(t *testing.T) {
	fix, recovery := runbookBlocks(t)
	raw, err := os.ReadFile(runbookDoc)
	require.NoError(t, err)
	doc := string(raw)
	at := strings.Index(doc, "### 8.1 ")
	require.GreaterOrEqual(t, at, 0)
	nl := at + strings.Index(doc[at:], "\n") + 1
	extra := "```sql\nSELECT 1;\n```\n\n"
	first := doc[:nl] + extra + doc[nl:]
	f, r, err := selectRunbookBlocks(first)
	require.NoError(t, err, "a block before the fix script")
	assert.Equal(t, fix, f)
	assert.Equal(t, recovery, r)

	between := strings.Replace(doc, "  5. **Recovery step", "     "+strings.ReplaceAll(strings.TrimSpace(extra), "\n", "\n     ")+"\n\n  5. **Recovery step", 1)
	f, r, err = selectRunbookBlocks(between)
	require.NoError(t, err, "a block between the two")
	assert.Equal(t, fix, f)
	assert.Equal(t, recovery, r)

	end := strings.Index(doc[at:], "\n## ")
	require.Greater(t, end, 0)
	f, r, err = selectRunbookBlocks(doc[:at+end] + "\n" + extra + doc[at+end:])
	require.NoError(t, err, "a block at the end of the section")
	assert.Equal(t, fix, f)
	assert.Equal(t, recovery, r)

	_, _, err = selectRunbookBlocks(doc + "\n## 99 later\n\n```sql\n:end_cmd;\n```\n")
	assert.NoError(t, err, "a block after the section ends is not part of it")
	_, _, err = selectRunbookBlocks(doc[:at] + "### 8.1 x\n\n```sql\nSELECT 1;\n```\n\n## 9\n")
	assert.ErrorContains(t, err, "the fix script), found 0")
	_, _, err = selectRunbookBlocks(doc[:at+end] + "\n```sql\n:end_cmd;\n```\n" + doc[at+end:])
	assert.ErrorContains(t, err, "the fix script), found 2")
	_, _, err = selectRunbookBlocks(doc[:at+end] + "\n```sql\nUPDATE schema_migrations SET dirty = false;\n```\n" + doc[at+end:])
	assert.ErrorContains(t, err, "the recovery), found 2")
	_, _, err = selectRunbookBlocks("no section")
	assert.ErrorContains(t, err, "section 8.1 not found")
	_, _, err = selectRunbookBlocks("### 8.1 x\nno end")
	assert.ErrorContains(t, err, "the end of section 8.1 not found")
}
