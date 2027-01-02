package repository_test

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/agreement/internal/adapter/repository"
	"tmf/services/agreement/internal/core/domain"
	"tmf/services/agreement/internal/core/ports"
)

const migrationsDir = "../../../internal/infrastructure/postgres/migrations"

func newUUID() string { return uuid.NewString() }

// migrated is a fresh database with every migration applied.
func migrated(t *testing.T, name string) *gorm.DB {
	t.Helper()
	url := freshDBURL(t, name)
	m, err := migrate.New("file://"+migrationsDir, url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Up())
	return openGorm(t, url)
}

// failOn makes every statement of db that contains substr fail, until the returned function turns
// it off. A callback cannot be removed, so it reads the switch.
func failOn(t *testing.T, db *gorm.DB, substr string) (off func()) {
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

func count(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
	return n
}

// auditMentionsFold counts the audit rows that still hold text, whatever its case.
func auditMentionsFold(t *testing.T, db *gorm.DB, text string) int64 {
	t.Helper()
	like := "%" + text + "%"
	return count(t, db, `SELECT count(*) FROM audit.logged_actions
		WHERE original_data::text ILIKE ? OR new_data::text ILIKE ? OR query ILIKE ? OR user_name ILIKE ?`, like, like, like, like)
}

func ledgered(t *testing.T, db *gorm.DB, id string) bool {
	t.Helper()
	return count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys.CustomerRef(id)) == 1
}

// seedAgreement stores an agreement as the service writes it, plus the free text a person could have
// put into the JSON documents, and returns its id.
func seedAgreement(t *testing.T, db *gorm.DB, customer, state string) string {
	t.Helper()
	id := newUUID()
	require.NoError(t, db.Exec(`INSERT INTO agreements (id, order_id, saga_id, customer_id, name, agreement_type, items, terms,
		valid_from, valid_until, signature_state, signature_representation, signed_at)
		VALUES (?, ?, 'saga-of-jane-doe', ?, ?, 'customer', ?::jsonb, ?::jsonb, '2026-12-01T10:00:00Z', '2027-01-01T10:00:00Z', ?, 'digital',
		        CASE WHEN ? = 'awaiting' THEN NULL ELSE '2026-12-02T10:00:00Z'::timestamp END)`,
		id, newUUID(), customer, "Customer agreement of Jane Doe",
		`[{"id":"i1","offeringId":"off-1","note":"Jane Doe wants it by Monday","phone":"+372 5555"},{"id":"i2"}]`,
		`[{"id":"standard-terms","description":"Standard terms.","signedBy":"Jane Doe"}]`,
		state, state).Error)
	return id
}

type agreementRow struct {
	CustomerID, SagaID, Name, Items, Terms, SignatureState string
	SignedAt                                               *time.Time
}

func rowOf(t *testing.T, db *gorm.DB, id string) agreementRow {
	t.Helper()
	var r agreementRow
	require.NoError(t, db.Raw(`SELECT customer_id, saga_id, name, items::text AS items, terms::text AS terms, signature_state, signed_at
		FROM agreements WHERE id = ?`, id).Scan(&r).Error)
	return r
}

func erase(t *testing.T, db *gorm.DB, id string) domain.ErasureResult {
	t.Helper()
	res, err := repository.NewErasureStore(db, testKeys).EraseCustomer(context.Background(), id)
	require.NoError(t, err)
	return res
}

// The customer's agreements, signed and awaiting, are kept anonymised: the customer link is a tombstone,
// the name, the saga id and every key of the documents the service does not write are gone; the order,
// the validity and the signature stay; another customer's agreement is untouched; the audit copies
// name nobody; the erase is audited as the system; the ledger holds the customer.
func TestErase_AnonymisesTheAgreementsAndKeepsTheContract(t *testing.T) {
	db := migrated(t, "agreement_erase_basic")
	signed := seedAgreement(t, db, "erase-me", "signed")
	awaiting := seedAgreement(t, db, "erase-me", "awaiting")
	other := seedAgreement(t, db, "other", "awaiting")
	before := rowOf(t, db, signed)
	started := time.Now()

	res := erase(t, db, "erase-me")

	assert.EqualValues(t, 2, res.Agreements)
	assert.Positive(t, res.AuditRows)
	assert.True(t, res.Found())
	for _, id := range []string{signed, awaiting} {
		got := rowOf(t, db, id)
		assert.True(t, domain.IsTombstone(got.CustomerID), "customer_id is %q", got.CustomerID)
		assert.Empty(t, got.SagaID)
		assert.Equal(t, domain.ErasedName, got.Name)
		assert.JSONEq(t, `[{"id":"i1","offeringId":"off-1"},{"id":"i2"}]`, got.Items, "only the keys the service writes stay")
		assert.JSONEq(t, `[{"id":"standard-terms","description":"Standard terms."}]`, got.Terms)
	}
	got := rowOf(t, db, signed)
	assert.Equal(t, "signed", got.SignatureState, "the signature is the record: kept")
	assert.Equal(t, before.SignedAt, got.SignedAt)
	assert.Equal(t, rowOf(t, db, signed).CustomerID, rowOf(t, db, awaiting).CustomerID, "one tombstone per erase")
	assert.Equal(t, "other", rowOf(t, db, other).CustomerID)
	assert.Contains(t, rowOf(t, db, other).Name, "Jane Doe", "another customer's row is untouched")
	assert.True(t, ledgered(t, db, "erase-me"))
	assert.False(t, ledgered(t, db, "other"))
	assert.Zero(t, auditMentionsFold(t, db, "erase-me"), "no audit copy names the customer")
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data::text ILIKE '%Jane Doe%'`),
		"only the other customer's audit copy keeps the text")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action_tstamp_clk > ? AND user_name <> 'system.agreement'`, started),
		"the erase is audited as the system user")
}

// A second delivery changes nothing and still succeeds; an unknown customer is nothing found.
func TestErase_IsIdempotentAndUnknownIsNothingFound(t *testing.T) {
	db := migrated(t, "agreement_erase_idem")
	id := seedAgreement(t, db, "erase-me", "signed")
	erase(t, db, "erase-me")
	first := rowOf(t, db, id)

	res := erase(t, db, "erase-me")

	assert.Zero(t, res.Agreements)
	assert.False(t, res.Found())
	assert.Equal(t, first, rowOf(t, db, id), "the rerun creates no second tombstone id")
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM erased_customers`))
	assert.Zero(t, erase(t, db, "never-seen").Agreements)
	assert.True(t, ledgered(t, db, "never-seen"), "an erase that ran is ledgered, found or not")
}

// The id of the event in any form of a uuid finds the rows stored under the canonical one.
func TestErase_FindsTheCustomerWhateverTheFormOfTheId(t *testing.T) {
	db := migrated(t, "agreement_erase_forms")
	const lower = "0a1b2c3d-0000-4000-8000-abcdef012345"
	for _, form := range []string{strings.ToUpper(lower), "{" + lower + "}", "urn:uuid:" + lower, strings.ReplaceAll(lower, "-", ""), "  " + lower + " "} {
		id := seedAgreement(t, db, form, "awaiting")
		assert.Equal(t, lower, rowOf(t, db, id).CustomerID, "stored canonical: %s", form)
		res := erase(t, db, form)
		assert.EqualValues(t, 1, res.Agreements, form)
		assert.True(t, domain.IsTombstone(rowOf(t, db, id).CustomerID), form)
	}
	assert.True(t, ledgered(t, db, strings.ToUpper(lower)))
}

// The erase's statements fail one by one: nothing is half erased (one transaction).
func TestErase_FailuresRollBack(t *testing.T) {
	for _, substr := range []string{"set_config", "pg_advisory_xact_lock", "UPDATE agreements", "audit.redact_subject", "INSERT INTO erased_customers"} {
		t.Run(substr, func(t *testing.T) {
			db := migrated(t, "agreement_erase_fail")
			id := seedAgreement(t, db, "erase-me", "signed")
			off := failOn(t, db, substr)

			_, err := repository.NewErasureStore(db, testKeys).EraseCustomer(context.Background(), "erase-me")

			require.ErrorIs(t, err, errInjected)
			off()
			assert.Equal(t, "erase-me", rowOf(t, db, id).CustomerID, "rolled back")
			assert.False(t, ledgered(t, db, "erase-me"))
			assert.NotZero(t, auditMentionsFold(t, db, "erase-me"), "nothing was redacted")
		})
	}
}

// An order completed after the customer was erased (evt.order.management.completed redelivered, the
// checkout still running) is stored as the legal record it is, but anonymised under a tombstone of its
// own: never under the erased id, and its audit copy names nobody.
func TestCreateAgreement_AfterTheEraseIsStoredAnonymised(t *testing.T) {
	db := migrated(t, "agreement_late_create")
	repo := repository.NewRepository(db, testKeys)
	const upper, lower = "0A1B2C3D-0000-4000-8000-ABCDEF012345", "0a1b2c3d-0000-4000-8000-abcdef012345"
	erase(t, db, lower)
	late := newAgreement(newUUID(), upper, t0)
	late.Name = "Customer agreement of Jane Doe"
	// The event's user is the customer's own id, in the form the BFF took from the token.
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, upper)

	require.NoError(t, repo.CreateAgreement(ctx, late))

	got, err := repo.GetAgreement(ctx, late.ID)
	require.NoError(t, err)
	assert.True(t, domain.IsTombstone(got.CustomerID), "stored under %q", got.CustomerID)
	assert.Equal(t, domain.ErasedName, got.Name)
	assert.Empty(t, got.SagaID)
	assert.Equal(t, late.OrderID, got.OrderID, "the contract is kept")
	assert.Equal(t, late.Items, got.Items)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM agreements WHERE customer_id = ?`, lower))
	assert.Zero(t, auditMentionsFold(t, db, lower), "neither the id nor the actor reached the audit trail")
	assert.Zero(t, auditMentionsFold(t, db, "Jane Doe"))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data ->> 'id' = ? AND user_name = 'system.agreement'`, late.ID),
		"audited as the system, not as the erased customer")
	// A second late delivery for the same order creates nothing more.
	require.NoError(t, repo.CreateAgreement(ctx, newAgreement(late.OrderID, upper, t0)))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM agreements WHERE order_id = ?`, late.OrderID))
}

// A customer who was not erased is stored under the customer's id, and the actor is audited.
func TestCreateAgreement_OfALiveCustomerIsStoredCanonicalAndAudited(t *testing.T) {
	db := migrated(t, "agreement_live_create")
	repo := repository.NewRepository(db, testKeys)
	const upper, lower = "0A1B2C3D-0000-4000-8000-ABCDEF012345", "0a1b2c3d-0000-4000-8000-abcdef012345"
	a := newAgreement(newUUID(), upper, t0)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, upper)

	require.NoError(t, repo.CreateAgreement(ctx, a))

	got, err := repo.GetAgreement(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, lower, got.CustomerID)
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data ->> 'id' = ? AND user_name = ?`, a.ID, lower),
		"the actor is recorded in the canonical form")
	list, err := repo.ListAgreements(ctx, ports.Filter{CustomerID: upper}, 0, 10)
	require.NoError(t, err)
	assert.Len(t, list, 1, "the list finds it whatever the form of the id")
}

// A signature of an erased customer's own (the actor is the customer's id) never writes that id
// into the audit trail again: the answer is attributed to the system.
func TestSaveSignature_ByAnErasedActorIsAuditedAsTheSystem(t *testing.T) {
	db := migrated(t, "agreement_late_sign")
	repo := repository.NewRepository(db, testKeys)
	a := newAgreement(newUUID(), "someone-else", t0)
	require.NoError(t, repo.CreateAgreement(context.Background(), a))
	const customer = "0a1b2c3d-0000-4000-8000-abcdef012345"
	erase(t, db, customer)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, strings.ToUpper(customer))
	at := t0.Add(time.Hour)
	signed := a
	signed.SignatureState, signed.SignatureRepresentation, signed.SignedAt, signed.UpdatedAt = domain.SignatureSigned, domain.RepresentationDigital, &at, at

	require.NoError(t, repo.SaveSignature(ctx, signed, domain.SignatureAwaiting))

	assert.Zero(t, auditMentionsFold(t, db, customer))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action = 'U' AND new_data ->> 'id' = ? AND user_name = 'system.agreement'`, a.ID))
}

// The actor pseudonymisation (PERSONAL_DATA.md 4.8, owner decision 2026-12-29): the customer's own
// signature carries the customer's id as the actor, so the erase replaces every user_name equal to it
// by the tombstone, also on an audit row about another customer's agreement (which keeps its data and
// loses only the actor and the statement text). Staff names stay.
func TestErase_PseudonymisesTheCustomersOwnActorName(t *testing.T) {
	db := migrated(t, "agreement_erase_actor")
	repo := repository.NewRepository(db, testKeys)
	const customer = "0a1b2c3d-0000-4000-8000-abcdef012345"
	mine := newAgreement(newUUID(), customer, t0)
	foreign := newAgreement(newUUID(), "someone-else", t0)
	staffCtx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "Staff.Bob")
	selfCtx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, strings.ToUpper(customer))
	require.NoError(t, repo.CreateAgreement(staffCtx, mine))
	require.NoError(t, repo.CreateAgreement(selfCtx, foreign))
	at := t0.Add(time.Hour)
	signed := mine
	signed.SignatureState, signed.SignatureRepresentation, signed.SignedAt, signed.UpdatedAt = domain.SignatureSigned, domain.RepresentationDigital, &at, at
	require.NoError(t, repo.SaveSignature(selfCtx, signed, domain.SignatureAwaiting))
	require.EqualValues(t, 2, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer))

	erase(t, db, customer)

	assert.Zero(t, auditMentionsFold(t, db, customer), "the id is gone from user_name, data and statement text")
	assert.EqualValues(t, 2, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name LIKE 'erased-%'`))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'Staff.Bob'`), "a staff name is kept")
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data ->> 'id' = ? AND user_name LIKE 'erased-%' AND query IS NULL
		AND new_data ->> 'redacted' IS NULL`, foreign.ID), "the other customer's row keeps its data, loses the actor and the statement")
}

// The late-write guard serialises with the erase: whatever interleaving, nothing carries the customer
// after the erase and the ledger holds it.
func TestErase_RacesWithCreatesWithoutLeavingTheCustomer(t *testing.T) {
	db := migrated(t, "agreement_erase_race")
	repo := repository.NewRepository(db, testKeys)
	const customer = "0a1b2c3d-0000-4000-8000-abcdef012345"
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, customer)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, repo.CreateAgreement(ctx, newAgreement(newUUID(), customer, t0)))
		}()
		if i == 5 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := repository.NewErasureStore(db, testKeys).EraseCustomer(context.Background(), customer)
				assert.NoError(t, err)
			}()
		}
	}
	wg.Wait()

	assert.EqualValues(t, 12, count(t, db, `SELECT count(*) FROM agreements`))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM agreements WHERE customer_id = ?`, customer))
	assert.True(t, ledgered(t, db, customer))
	assert.Zero(t, auditMentionsFold(t, db, customer))
}

// The late-write guard's statements fail one by one.
func TestCreateAgreement_GuardFailures(t *testing.T) {
	for _, substr := range []string{"pg_advisory_xact_lock", "SELECT EXISTS"} {
		t.Run(substr, func(t *testing.T) {
			db := migrated(t, "agreement_guard_fail")
			failOn(t, db, substr)
			ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")

			err := repository.NewRepository(db, testKeys).CreateAgreement(ctx, newAgreement(newUUID(), "c", t0))

			require.ErrorIs(t, err, errInjected)
		})
	}
}

// The anonymising update copes with documents that are empty or hold no id.
func TestErase_ProjectsEmptyAndOddDocuments(t *testing.T) {
	db := migrated(t, "agreement_erase_docs")
	id := seedAgreement(t, db, "erase-me", "awaiting")
	require.NoError(t, db.Exec(`UPDATE agreements SET items = '[]', terms = '[{"description":"only text"},"x"]' WHERE id = ?`, id).Error)

	erase(t, db, "erase-me")

	got := rowOf(t, db, id)
	assert.JSONEq(t, `[]`, got.Items)
	assert.JSONEq(t, `[{"description":"only text"},{}]`, got.Terms)
}

// The committed migrations are the kit's rendering of its templates, so every service has the same
// SQL; a hand edit or a changed template shows here.
func TestMigrationsAreTheKitsTemplates(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(migrationsDir, name))
		require.NoError(t, err)
		return string(b)
	}
	up, down := erasure.LedgerMigration()
	assert.Equal(t, up, read("000005_erased_customers.up.sql"))
	lossy := read("000005_erased_customers.down.sql")
	assert.True(t, strings.HasPrefix(lossy, "-- LOSSY:"), "a down file that drops data says so (MIGRATIONS.md s.4)")
	assert.Equal(t, down, lossy[strings.Index(lossy, "\n")+1:])
	auditUp, auditDown, err := erasure.AuditRedactMigration(auditRedactConfig())
	require.NoError(t, err)
	assert.Equal(t, auditUp, read("000007_audit_redact_subject.up.sql"))
	assert.Equal(t, auditDown, read("000007_audit_redact_subject.down.sql"))
	assert.Contains(t, auditUp, "PseudonymiseActor is on", "the customer's own signature carries the customer id as the actor")
}

// auditRedactConfig is what this service decides about the audit redaction: what a redacted
// agreements row keeps. The name, the saga id, the items and the terms are dropped.
func auditRedactConfig() erasure.AuditRedactConfig {
	return erasure.AuditRedactConfig{
		AppRole: "CURRENT_USER", PseudonymiseActor: true,
		Tables: []erasure.AuditTable{{Name: "agreements", Keep: []string{
			"id", "order_id", "version", "agreement_type", "valid_from", "valid_until", "signature_state", "signature_representation", "signed_at", "created_at", "updated_at"}}},
	}
}

// The whitelist keeps every column of agreements except the personal ones: a column added later
// must be decided here, not leak into a redacted audit row by default.
func TestAuditWhitelistCoversTheNonPersonalColumns(t *testing.T) {
	db := migrated(t, "agreement_audit_whitelist")
	up, err := os.ReadFile(filepath.Join(migrationsDir, "000007_audit_redact_subject.up.sql"))
	require.NoError(t, err)
	start := strings.Index(string(up), "$cfg$") + len("$cfg$")
	end := strings.Index(string(up)[start:], "$cfg$") + start
	var cfg map[string]struct {
		Keep []string `json:"keep"`
	}
	require.NoError(t, json.Unmarshal(up[start:end], &cfg))
	dropped := map[string]bool{"customer_id": true, "saga_id": true, "name": true, "items": true, "terms": true}
	var cols []string
	require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = 'agreements' AND table_schema = 'public' ORDER BY ordinal_position`).Scan(&cols).Error)
	kept := map[string]bool{}
	for _, k := range cfg["agreements"].Keep {
		kept[k] = true
	}
	for _, c := range cols {
		assert.Equal(t, !dropped[c], kept[c], "agreements.%s: kept in a redacted audit row must be decided", c)
	}
}

// Migration 000006 on a database that holds rows written by the previous release: ids in other forms
// become canonical in the table and in the audit copies (also user_name when it is a uuid), a staff name
// is left, and the trigger keeps the next write canonical. A database already canonical changes nothing.
func TestMigration000006_RewritesExistingRowsAndAuditCopies(t *testing.T) {
	url := freshDBURL(t, "agreement_migration_canonical")
	m, err := migrate.New("file://"+migrationsDir, url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Migrate(5))
	db := openGorm(t, url)
	const upper, lower = "0A1B2C3D-0000-4000-8000-ABCDEF012345", "0a1b2c3d-0000-4000-8000-abcdef012345"
	id := newUUID()
	require.NoError(t, db.Exec(`INSERT INTO agreements (id, order_id, customer_id, name, agreement_type, valid_from, valid_until)
		VALUES (?, ?, ?, 'n', 'customer', now(), now())`, id, newUUID(), "{"+upper+"}").Error)
	require.NoError(t, db.Exec(`UPDATE audit.logged_actions SET user_name = ?`, upper).Error)
	require.NoError(t, db.Exec(`INSERT INTO audit.logged_actions (table_name, schema_name, user_name, action, original_data, new_data)
		VALUES ('agreements', 'public', 'Staff.Bob', 'U', ?::jsonb, ?::jsonb)`, `{"customer_id":"`+upper+`"}`, `{"customer_id":"`+upper+`"}`).Error)
	require.NoError(t, db.Exec(`INSERT INTO audit.logged_actions (table_name, schema_name, user_name, action, new_data)
		VALUES ('other', 'public', ?, 'I', ?::jsonb)`, upper, `{"customer_id":"`+upper+`"}`).Error)

	require.NoError(t, m.Migrate(6))

	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM agreements WHERE customer_id = ?`, lower))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'agreements' AND user_name = ?`, lower), "the uuid actor is canonical")
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'Staff.Bob'`))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'agreements' AND original_data ->> 'customer_id' = ? AND new_data ->> 'customer_id' = ?`, lower, lower))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'other' AND user_name = ? AND new_data ->> 'customer_id' = ?`, upper, upper),
		"another table's audit rows are not touched")
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger_agreements' AND tgenabled = 'O'`), "the audit trigger is back on")

	require.NoError(t, db.Exec(`UPDATE agreements SET customer_id = ? WHERE id = ?`, upper, id).Error)
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM agreements WHERE customer_id = ?`, lower))

	require.NoError(t, m.Steps(-1), "000006 down")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM pg_proc WHERE proname IN ('canonical_customer_id', 'canonicalise_customer_id')`))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM agreements WHERE customer_id = ?`, lower), "the data stays canonical (documented no-op)")
	require.NoError(t, m.Up(), "and up again")
}

// 000005 and 000007 walk down and up again.
func TestMigrations000005And000007RoundTrip(t *testing.T) {
	url := freshDBURL(t, "agreement_migration_erasure_roundtrip")
	m, err := migrate.New("file://"+migrationsDir, url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Up())
	db := openGorm(t, url)
	has := func(q string) bool { return count(t, db, q) == 1 }

	require.NoError(t, m.Steps(-1)) // 000014: the (text)-signature lookup, back to the name-only one
	require.NoError(t, m.Steps(-4)) // 000013 (the indexed lookup function) and 000010 to 000012 (its indexes): see audit_index_migrations_test.go
	require.NoError(t, m.Steps(-1)) // 000009: the pinned trigger function, back to the unpinned one
	assert.EqualValues(t, 0, count(t, db, `SELECT count(*) FROM pg_proc WHERE proname = 'canonicalise_customer_id' AND proconfig IS NOT NULL`))
	require.NoError(t, m.Steps(-1)) // 000008: the stricter canonical function, back to the previous one
	assert.True(t, has(`SELECT count(*) FROM pg_proc WHERE proname = 'canonical_customer_id'`))
	require.NoError(t, m.Steps(-1))
	assert.False(t, has(`SELECT count(*) FROM pg_proc WHERE proname = 'redact_subject'`))
	require.NoError(t, m.Steps(-1))
	require.NoError(t, m.Steps(-1))
	assert.False(t, has(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`))
	require.NoError(t, m.Up())
	assert.True(t, has(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`))
	assert.True(t, has(`SELECT count(*) FROM pg_proc WHERE proname = 'redact_subject'`))
}

// An erase that commits between the use case's read and SaveSignature must not let the signature
// land on the anonymised row: the update refuses it and the answer is the customerErased one.
func TestSaveSignature_RefusesAnAnonymisedAgreement(t *testing.T) {
	db := migrated(t, "agreement_sign_after_erase")
	repo := repository.NewRepository(db, testKeys)
	const customer = "0a1b2c3d-0000-4000-8000-abcdef012345"
	a := newAgreement(newUUID(), customer, t0)
	require.NoError(t, repo.CreateAgreement(context.Background(), a))
	erase(t, db, customer)
	at := t0.Add(time.Hour)
	signed := a
	signed.SignatureState, signed.SignatureRepresentation, signed.SignedAt, signed.UpdatedAt = domain.SignatureSigned, domain.RepresentationDigital, &at, at

	err := repo.SaveSignature(context.Background(), signed, domain.SignatureAwaiting)

	assert.ErrorIs(t, err, domain.ErrCustomerErased)
	got, err := repo.GetAgreement(context.Background(), a.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.SignatureAwaiting, got.SignatureState, "nothing was written")
	assert.Nil(t, got.SignedAt)
}

// A failing look-up of why the update matched nothing is reported, not mistaken for a conflict.
func TestSaveSignature_TombstoneLookupFailure(t *testing.T) {
	db := migrated(t, "agreement_sign_lookup_fail")
	repo := repository.NewRepository(db, testKeys)
	a := newAgreement(newUUID(), "c", t0)
	require.NoError(t, repo.CreateAgreement(context.Background(), a))
	failWhen(t, db, "query", "agreements")

	err := repo.SaveSignature(context.Background(), a, domain.SignatureSigned)

	assert.ErrorIs(t, err, errInjected)
}

// Migration 000009: the trigger function runs with the search_path pinned to pg_catalog, the schema of
// canonical_customer_id and pg_temp, so a same-named function in a schema the session puts first is
// not called. The hostile function would store a marker instead of the canonical id.
func TestMigration000009_TriggerIgnoresAHostileSearchPath(t *testing.T) {
	db := migrated(t, "agreement_pinned_trigger")
	require.NoError(t, db.Exec(`CREATE SCHEMA hostile`).Error)
	require.NoError(t, db.Exec(`CREATE FUNCTION hostile.canonical_customer_id(id text) RETURNS text LANGUAGE sql AS $$ SELECT 'hijacked' $$`).Error)
	var cfg []string
	require.NoError(t, db.Raw(`SELECT proconfig FROM pg_proc WHERE proname = 'canonicalise_customer_id'`).Scan(&cfg).Error)
	assert.Contains(t, strings.Join(cfg, ","), "search_path=pg_catalog, public, pg_temp")

	const upper, lower = "0A1B2C3D-0000-4000-8000-ABCDEF012345", "0a1b2c3d-0000-4000-8000-abcdef012345"
	id := newUUID()
	sqlDB, err := db.DB()
	require.NoError(t, err)
	conn, err := sqlDB.Conn(context.Background())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(context.Background(), `SET search_path = hostile, public`)
	require.NoError(t, err)
	_, err = conn.ExecContext(context.Background(), `INSERT INTO agreements (id, order_id, customer_id, name, agreement_type, valid_from, valid_until)
		VALUES ($1, $2, $3, 'n', 'customer', now(), now())`, id, newUUID(), upper)
	require.NoError(t, err)

	var stored string
	require.NoError(t, conn.QueryRowContext(context.Background(), `SELECT customer_id FROM public.agreements WHERE id = $1`, id).Scan(&stored))
	assert.Equal(t, lower, stored, "the trigger called the real function, not the one first on the path")
}

// Migration 000014: the lookup resolves the (text) signature only. An overload with another signature in a
// schema on the search_path (created before 000006, so it is the older row in the catalog) is not taken
// for canonical_customer_id(text): the trigger still works afterwards.
func TestMigration000014_IgnoresAnOverloadInAnotherSchema(t *testing.T) {
	u, err := url.Parse(freshDBURL(t, "agreement_overload"))
	require.NoError(t, err)
	plain := openGorm(t, u.String())
	require.NoError(t, plain.Exec(`CREATE SCHEMA other`).Error)
	require.NoError(t, plain.Exec(`CREATE FUNCTION other.canonical_customer_id(id integer) RETURNS integer LANGUAGE sql AS $$ SELECT id $$`).Error)

	q := u.Query()
	q.Set("search_path", "public,other")
	u.RawQuery = q.Encode()
	m, err := migrate.New("file://"+migrationsDir, u.String())
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Up())

	const upper, lower = "0A1B2C3D-0000-4000-8000-ABCDEF012345", "0a1b2c3d-0000-4000-8000-abcdef012345"
	var stored string
	require.NoError(t, plain.Raw(`INSERT INTO agreements (id, order_id, customer_id, name, agreement_type, valid_from, valid_until)
		VALUES (?, ?, ?, 'n', 'customer', now(), now()) RETURNING customer_id`, newUUID(), newUUID(), upper).Scan(&stored).Error)
	assert.Equal(t, lower, stored, "the trigger resolved the text function, not the integer overload")
}

// Migration 000014 names what is wrong when canonical_customer_id(text) is not visible.
func TestMigration000014_MissingFunctionIsAClearError(t *testing.T) {
	url := freshDBURL(t, "agreement_missing_fn")
	m, err := migrate.New("file://"+migrationsDir, url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Migrate(13))
	require.NoError(t, openGorm(t, url).Exec(`DROP FUNCTION canonical_customer_id(text) CASCADE`).Error)
	err = m.Up()
	require.Error(t, err)
	// golang-migrate echoes the migration source in its error, and the source contains the RAISE
	// text, so match only the server-side part ("(details: pq: <message> (<sqlstate>))"): it is
	// there only when the database really raised it.
	_, serverSide, found := strings.Cut(err.Error(), "(details: pq: ")
	require.True(t, found, "error carries no server-side detail: %v", err)
	assert.Contains(t, serverSide, "canonical_customer_id(text) is not visible on the search_path")
	assert.Contains(t, serverSide, "(P0001)")
}
