package repository_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/customer-engagement/internal/adapter/repository"
	"tmf/services/customer-engagement/internal/core/domain"
)

var testKeys = func() *erasure.Keys {
	k, err := erasure.LoadConsumerKeys(func(n string) string {
		if n == erasure.EnvAppEnv {
			return "test"
		}
		return ""
	})
	if err != nil {
		panic(err)
	}
	return k
}()

var errInjected = errors.New("injected failure")

// failSQL makes every statement of db that contains substr fail, until the returned function turns
// it off. A callback cannot be removed, so it reads the switch.
func failSQL(t *testing.T, db *gorm.DB, substr string) (off func()) {
	t.Helper()
	var active atomic.Bool
	active.Store(true)
	hook := func(tx *gorm.DB) {
		if active.Load() && strings.Contains(tx.Statement.SQL.String(), substr) {
			_ = tx.AddError(errInjected)
		}
	}
	name := "fail:" + substr
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register(name, hook))
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register(name, hook))
	return func() { active.Store(false) }
}

// auditMentionsFold counts the audit rows that still hold text, whatever its case.
func auditMentionsFold(t *testing.T, db *gorm.DB, text string) int64 {
	t.Helper()
	like := "%" + text + "%"
	return scalar(t, db, `SELECT count(*) FROM audit.logged_actions
		WHERE original_data::text ILIKE ? OR new_data::text ILIKE ? OR query ILIKE ? OR user_name ILIKE ?`, like, like, like, like)
}

func ledgered(t *testing.T, db *gorm.DB, id string) bool {
	t.Helper()
	return scalar(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys.CustomerRef(id)) == 1
}

// ofCustomer is the context of a write made by the customer themself: the actor is their id.
func ofCustomer(id string) context.Context {
	return context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, id)
}

// seedCustomer stores what the service keeps of a customer through its own write paths, every one of
// them audited: two notifications (an order and a bill), a redeemed accrual and a dead letter.
// The customer is the actor of the writes, as a self-service call is (in whatever spelling of the id
// it is given: the use case canonicalises the id it stores, the actor is canonicalised by the audit user).
func seedCustomer(t *testing.T, db *gorm.DB, repo *repository.Repo, spelling string) {
	t.Helper()
	customer := domain.CanonicalCustomerID(spelling)
	// A token subject is never padded with blanks; the id of an event may be (domain trims it).
	ctx := ofCustomer(strings.TrimSpace(spelling))
	tm := repository.NewTransactionManager(db)
	order := uuid.NewString()
	require.NoError(t, tm.Run(ctx, func(ctx context.Context) error {
		if _, _, err := repo.CreateMessage(ctx, domain.NewMessage(domain.TypeOrderCreated, customer, order, t0)); err != nil {
			return err
		}
		if _, _, err := repo.CreateMessage(ctx, domain.NewBillMessage(domain.BillEvent{
			BillID: uuid.NewString(), CustomerID: customer, Period: "2026-12", Currency: "EUR", Gross: "1.00", AmountDue: "1.00",
			BillDate: "2026-12-25T10:00:00Z"}, t0)); err != nil {
			return err
		}
		if _, err := repo.Accrue(ctx, accrual(customer, order, 10), uuid.NewString()); err != nil {
			return err
		}
		_, err := repo.Redeem(ctx, uuid.NewString(), customer, 4, "ref-"+customer, t0)
		return err
	}))
}

func erase(t *testing.T, db *gorm.DB, id string) domain.ErasureResult {
	t.Helper()
	res, err := repository.NewEraser(db, testKeys).EraseCustomer(context.Background(), id)
	require.NoError(t, err)
	return res
}

func tableCount(t *testing.T, db *gorm.DB, table, customer string) int64 {
	t.Helper()
	return scalar(t, db, `SELECT count(*) FROM `+table+` WHERE customer_id = ?`, customer)
}

// The customer's messages, account, accruals and ledger are deleted (the points are forfeited);
// another customer's rows are untouched; no audit copy names the customer; the erase is audited as
// the system; the ledger holds the customer.
func TestErase_DeletesTheCustomersDataAndRedactsTheAudit(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db, repository.WithErasureKeys(testKeys))
	seedCustomer(t, db, repo, "erase-me")
	seedCustomer(t, db, repo, "other")
	require.EqualValues(t, 2, tableCount(t, db, "communication_messages", "erase-me"))
	require.EqualValues(t, 1, scalar(t, db, `SELECT balance FROM loyalty_accounts WHERE customer_id = 'erase-me'`)/6, "6 points left")
	started := scalar(t, db, `SELECT txid_current()`)

	res := erase(t, db, "erase-me")

	assert.EqualValues(t, 2, res.Messages)
	assert.EqualValues(t, 1, res.Accounts)
	assert.EqualValues(t, 1, res.Accruals)
	assert.EqualValues(t, 2, res.Transactions, "the lot and the redemption")
	assert.Positive(t, res.AuditRows)
	assert.True(t, res.Found())
	for _, table := range []string{"communication_messages", "loyalty_accounts", "loyalty_accruals", "loyalty_transactions"} {
		assert.Zero(t, tableCount(t, db, table, "erase-me"), table)
		assert.Positive(t, tableCount(t, db, table, "other"), "%s: another customer's rows stay", table)
	}
	assert.True(t, ledgered(t, db, "erase-me"))
	assert.False(t, ledgered(t, db, "other"))
	assert.Zero(t, auditMentionsFold(t, db, "erase-me"), "no audit copy names the customer, as data or as the actor")
	assert.Positive(t, auditMentionsFold(t, db, "other"), "another customer's audit rows are not redacted")
	assert.Zero(t, scalar(t, db, `SELECT count(*) FROM audit.logged_actions WHERE transaction_id > ? AND user_name <> 'system.customer-engagement'`, started),
		"the erase is audited as the system user")
	assert.EqualValues(t, 0, scalar(t, db, `SELECT count(*) FROM audit.logged_actions WHERE query LIKE '%erase-me%'`))
}

// A second delivery changes nothing and still succeeds; an unknown customer is nothing found (and
// is ledgered all the same: an erase that ran is a tombstone).
func TestErase_IsIdempotentAndUnknownIsNothingFound(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	seedCustomer(t, db, repo, "erase-me")
	require.True(t, erase(t, db, "erase-me").Found())

	res := erase(t, db, "erase-me")

	assert.False(t, res.Found())
	assert.EqualValues(t, 1, scalar(t, db, `SELECT count(*) FROM erased_customers`))
	assert.False(t, erase(t, db, "never-seen").Found())
	assert.True(t, ledgered(t, db, "never-seen"))
}

// The id of the event in any form of a uuid finds the rows stored under the canonical one.
func TestErase_FindsTheCustomerWhateverTheFormOfTheId(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	for _, form := range canonicalForms() {
		seedCustomer(t, db, repo, form)
		require.EqualValues(t, 2, tableCount(t, db, "communication_messages", canonLower), "stored canonical: %q", form)
		res := erase(t, db, form)
		assert.EqualValues(t, 2, res.Messages, "%q", form)
		assert.Zero(t, tableCount(t, db, "communication_messages", canonLower), "%q", form)
		assert.Zero(t, auditMentionsFold(t, db, canonLower), "%q: the canonical actor is pseudonymised", form)
	}
	assert.True(t, ledgered(t, db, canonUpper))
	assert.True(t, ledgered(t, db, "urn:uuid:"+canonUpper))
}

// An id the kit refuses (blank, over 255 characters) is an error before anything runs.
func TestErase_RefusesAnInvalidId(t *testing.T) {
	db := newDB(t)
	for _, id := range []string{"", "   ", strings.Repeat("x", 256)} {
		_, err := repository.NewEraser(db, testKeys).EraseCustomer(context.Background(), id)
		assert.Error(t, err, "%q", id)
	}
	assert.Zero(t, scalar(t, db, `SELECT count(*) FROM erased_customers`))
}

// The erase's statements fail one by one: nothing is half erased (one transaction).
func TestErase_FailuresRollBack(t *testing.T) {
	for _, substr := range []string{"set_config", "pg_advisory_xact_lock", "DELETE FROM loyalty_transactions", "DELETE FROM loyalty_accruals",
		"DELETE FROM loyalty_accounts", "DELETE FROM communication_messages", "audit.redact_subject", "INSERT INTO erased_customers"} {
		t.Run(substr, func(t *testing.T) {
			db := newDB(t)
			repo := repository.NewRepo(db)
			seedCustomer(t, db, repo, "erase-me")
			off := failSQL(t, db, substr)

			_, err := repository.NewEraser(db, testKeys).EraseCustomer(context.Background(), "erase-me")

			require.ErrorIs(t, err, errInjected)
			off()
			assert.EqualValues(t, 2, tableCount(t, db, "communication_messages", "erase-me"), "rolled back")
			assert.EqualValues(t, 1, tableCount(t, db, "loyalty_accounts", "erase-me"))
			assert.False(t, ledgered(t, db, "erase-me"))
			assert.NotZero(t, auditMentionsFold(t, db, "erase-me"), "nothing was redacted")
		})
	}
}

// After the erase every write that could recreate the customer's data refuses: a late order event
// (notification, accrual) and a late dead letter store nothing, in any form of the id.
func TestWritesAfterTheErase_StoreNothingOfTheCustomer(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db, repository.WithErasureKeys(testKeys))
	erase(t, db, canonLower)
	tm := repository.NewTransactionManager(db)
	for _, form := range canonicalForms() {
		err := tm.Run(ofCustomer(form), func(ctx context.Context) error {
			_, _, err := repo.CreateMessage(ctx, domain.NewMessage(domain.TypeOrderCreated, form, uuid.NewString(), t0))
			return err
		})
		assert.ErrorIs(t, err, domain.ErrCustomerErased, "message %q", form)

		err = tm.Run(ofCustomer(form), func(ctx context.Context) error {
			_, err := repo.Accrue(ctx, accrual(form, uuid.NewString(), 5), uuid.NewString())
			return err
		})
		assert.ErrorIs(t, err, domain.ErrCustomerErased, "accrual %q", form)

		err = tm.Run(ofCustomer(form), func(ctx context.Context) error { return repo.SaveDeadLetter(ctx, aDeadLetterOf(form)) })
		assert.ErrorIs(t, err, domain.ErrCustomerErased, "dead letter %q", form)
	}
	for _, table := range []string{"communication_messages", "loyalty_accounts", "loyalty_accruals", "loyalty_transactions", "dead_lettered_completions"} {
		assert.Zero(t, scalar(t, db, `SELECT count(*) FROM `+table), table)
	}
	assert.Zero(t, auditMentionsFold(t, db, canonLower), "neither the id nor the actor reached the audit trail")

	// Another customer is written as before.
	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error {
		_, _, err := repo.CreateMessage(ctx, domain.NewMessage(domain.TypeOrderCreated, "live", uuid.NewString(), t0))
		return err
	}))
}

func aDeadLetterOf(customer string) domain.DeadLetter {
	d := aDeadLetter(domain.ReasonOther)
	d.CustomerID = customer
	return d
}

// Without the keys (the erasure consumer is off) no ledger is read and nothing is refused, even
// for an id that is in the ledger.
func TestWrites_WithoutKeysReadNoLedger(t *testing.T) {
	db := newDB(t)
	erase(t, db, "c1")
	repo := repository.NewRepo(db)

	require.NoError(t, repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
		_, _, err := repo.CreateMessage(ctx, domain.NewMessage(domain.TypeOrderCreated, "c1", uuid.NewString(), t0))
		return err
	}))
}

// A write with no customer has nothing to check.
func TestWrites_WithAKeyButNoCustomerReadNoLedger(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db, repository.WithErasureKeys(testKeys))
	off := failSQL(t, db, "erased_customers")
	defer off()

	require.NoError(t, repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
		return repo.SaveDeadLetter(ctx, aDeadLetterOf(""))
	}))
}

// The guard's statements fail one by one and the failure is returned, not read as "not erased".
func TestWrites_GuardFailures(t *testing.T) {
	for _, substr := range []string{"pg_advisory_xact_lock", "SELECT EXISTS"} {
		t.Run(substr, func(t *testing.T) {
			db := newDB(t)
			repo := repository.NewRepo(db, repository.WithErasureKeys(testKeys))
			failSQL(t, db, substr)

			err := repository.NewTransactionManager(db).Run(context.Background(), func(ctx context.Context) error {
				_, _, err := repo.CreateMessage(ctx, domain.NewMessage(domain.TypeOrderCreated, "c1", uuid.NewString(), t0))
				return err
			})

			require.ErrorIs(t, err, errInjected)
		})
	}
}

// The actor pseudonymisation (PERSONAL_DATA.md 4.8, owner decision 2026-12-29): the customer's own
// writes carry their id as the actor, so the erase replaces every user_name equal to it by the
// tombstone, also on an audit row about another customer's record (which keeps its data and loses only
// the actor and the statement text). A staff name stays.
func TestErase_PseudonymisesTheCustomersOwnActorName(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	tm := repository.NewTransactionManager(db)
	mine := uuid.NewString()
	foreignOrder := uuid.NewString()
	require.NoError(t, tm.Run(ofCustomer("Staff.Bob"), func(ctx context.Context) error {
		_, _, err := repo.CreateMessage(ctx, domain.NewMessage(domain.TypeOrderCreated, canonLower, mine, t0))
		return err
	}))
	require.NoError(t, tm.Run(ofCustomer(canonUpper), func(ctx context.Context) error {
		_, _, err := repo.CreateMessage(ctx, domain.NewMessage(domain.TypeOrderCreated, "someone-else", foreignOrder, t0))
		return err
	}))
	require.EqualValues(t, 1, scalar(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, canonLower), "recorded canonical")

	erase(t, db, canonLower)

	assert.Zero(t, auditMentionsFold(t, db, canonLower))
	assert.EqualValues(t, 1, scalar(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name LIKE 'erased-%'`))
	assert.Zero(t, scalar(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'Staff.Bob' AND new_data ->> 'redacted' IS NULL`),
		"the customer's message row written by staff is redacted")
	assert.EqualValues(t, 1, scalar(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'Staff.Bob'`), "a staff name is kept")
	assert.EqualValues(t, 1, scalar(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data ->> 'order_id' = ? AND user_name LIKE 'erased-%' AND query IS NULL
		AND new_data ->> 'redacted' IS NULL`, foreignOrder), "the other customer's row keeps its data, loses the actor and the statement")
}

// The late-write guard serialises with the erase: whatever the interleaving, nothing carries the
// customer after the erase and the ledger holds it.
func TestErase_RacesWithWritesWithoutLeavingTheCustomer(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db, repository.WithErasureKeys(testKeys))
	tm := repository.NewTransactionManager(db)
	var wg sync.WaitGroup
	var stored atomic.Int64
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := tm.Run(context.Background(), func(ctx context.Context) error {
				_, _, err := repo.CreateMessage(ctx, domain.NewMessage(domain.TypeOrderCreated, canonLower, uuid.NewString(), t0))
				return err
			})
			if err == nil {
				stored.Add(1)
			} else {
				assert.ErrorIs(t, err, domain.ErrCustomerErased)
			}
		}()
		if i == 5 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := repository.NewEraser(db, testKeys).EraseCustomer(context.Background(), canonLower)
				assert.NoError(t, err)
			}()
		}
	}
	wg.Wait()

	assert.Zero(t, tableCount(t, db, "communication_messages", canonLower))
	assert.True(t, ledgered(t, db, canonLower))
	assert.Zero(t, auditMentionsFold(t, db, canonLower))
}

// The committed migrations are the kit's rendering of its templates, so every service has the same SQL;
// a hand edit or a changed template shows here.
func TestMigrationsAreTheKitsTemplates(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("migrations", name))
		require.NoError(t, err)
		return string(b)
	}
	lock := "SET LOCAL lock_timeout = '5s';\n\n"
	up, down := erasure.LedgerMigration()
	assert.Equal(t, lock+up, read("000010_erased_customers.up.sql"))
	lossy := read("000010_erased_customers.down.sql")
	assert.True(t, strings.HasPrefix(lossy, "-- LOSSY:"), "a down file that drops data says so (MIGRATIONS.md s.4)")
	assert.Equal(t, lock+down, lossy[strings.Index(lossy, "\n")+1:])
	auditUp, auditDown, err := erasure.AuditRedactMigration(auditRedactConfig())
	require.NoError(t, err)
	assert.Equal(t, lock+auditUp, read("000011_audit_redact.up.sql"))
	assert.Equal(t, lock+auditDown, read("000011_audit_redact.down.sql"))
	assert.Contains(t, auditUp, "PseudonymiseActor is on", "the customer's own writes carry the customer id as the actor")
}

// auditRedactConfig is what this service decides about the audit redaction: what a redacted row keeps.
// Free text, subject, content, the reference of a redemption and the items and detail of a dead
// letter are dropped.
func auditRedactConfig() erasure.AuditRedactConfig {
	return erasure.AuditRedactConfig{
		AppRole: "current_user", PseudonymiseActor: true,
		Tables: []erasure.AuditTable{
			{Name: "communication_messages", Keep: keptColumns["communication_messages"]},
			{Name: "loyalty_accounts", Keep: keptColumns["loyalty_accounts"]},
			{Name: "loyalty_accruals", Keep: keptColumns["loyalty_accruals"]},
			{Name: "loyalty_transactions", Keep: keptColumns["loyalty_transactions"]},
			{Name: "dead_lettered_completions", Keep: keptColumns["dead_lettered_completions"]},
		},
	}
}

// keptColumns is, per audited table, the columns a redacted audit row keeps; every other column
// is personal (or free text) and dropped. customer_id is the id key, kept as the tombstone id.
var keptColumns = map[string][]string{
	"communication_messages":    {"id", "type", "channel_type", "state", "order_id", "bill_id", "created_at", "send_time", "attempts"},
	"loyalty_accounts":          {"id", "balance", "created_at", "updated_at"},
	"loyalty_accruals":          {"id", "order_id", "points", "basis", "customer_type", "currency", "created_at"},
	"loyalty_transactions":      {"id", "seq", "type", "points", "remaining", "order_id", "expires_at", "created_at"},
	"dead_lettered_completions": {"order_id", "reason", "state", "dead_lettered_at", "replays", "replayed_at"},
}

// The whitelist decides every column of every audited table: a column added later must be decided
// here, not leak into a redacted audit row by default.
func TestAuditWhitelistCoversTheNonPersonalColumns(t *testing.T) {
	db := newDB(t)
	raw, err := os.ReadFile(filepath.Join("migrations", "000011_audit_redact.up.sql"))
	require.NoError(t, err)
	start := strings.Index(string(raw), "$cfg$") + len("$cfg$")
	end := strings.Index(string(raw)[start:], "$cfg$") + start
	var cfg map[string]struct {
		Keep []string `json:"keep"`
	}
	require.NoError(t, json.Unmarshal(raw[start:end], &cfg))
	dropped := map[string]map[string]bool{
		"communication_messages":    {"customer_id": true, "subject": true, "content": true},
		"loyalty_accounts":          {"customer_id": true},
		"loyalty_accruals":          {"customer_id": true},
		"loyalty_transactions":      {"customer_id": true, "reference": true},
		"dead_lettered_completions": {"customer_id": true, "items": true, "detail": true},
	}
	for table, drop := range dropped {
		var cols []string
		require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = ? AND table_schema = 'public' ORDER BY ordinal_position`, table).Scan(&cols).Error)
		kept := map[string]bool{}
		for _, k := range cfg[table].Keep {
			kept[k] = true
		}
		for _, c := range cols {
			assert.Equal(t, !drop[c], kept[c], "%s.%s: kept in a redacted audit row must be decided", table, c)
		}
	}
}

// 000010 and 000011 walk down and up again; the down of the ledger says it is lossy.
func TestMigrations000010And000011RoundTrip(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	has := func(q string) bool { return scalar(t, db, q) == 1 }

	require.NoError(t, repository.Steps(url, -1))
	assert.False(t, has(`SELECT count(*) FROM pg_proc WHERE proname = 'redact_subject'`))
	require.NoError(t, repository.Steps(url, -1))
	assert.False(t, has(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`))
	require.NoError(t, repository.Steps(url, 2))
	assert.True(t, has(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`))
	assert.True(t, has(`SELECT count(*) FROM pg_proc WHERE proname = 'redact_subject'`))
}
