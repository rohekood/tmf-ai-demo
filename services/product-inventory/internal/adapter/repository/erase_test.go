package repository_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/product-inventory/internal/adapter/repository"
	"tmf/services/product-inventory/internal/core/domain"
)

// auditRow is one audit.logged_actions row of the products table.
type auditRow struct {
	Action       string
	UserName     string
	OriginalData *string
	NewData      *string
	Query        *string
}

// auditRowsOf returns the audit rows of the products table that name the product id, read with the
// connection of the test (the application role has no privilege on the audit table).
func auditRowsOf(t *testing.T, db *gorm.DB, productID string) []auditRow {
	t.Helper()
	var rows []auditRow
	require.NoError(t, db.Raw(`SELECT action, user_name, original_data::text AS original_data, new_data::text AS new_data, query
		FROM audit.logged_actions WHERE table_name = 'products'
		AND (original_data->>'id' = ? OR new_data->>'id' = ?) ORDER BY action_tstamp_clk`, productID, productID).Scan(&rows).Error)
	return rows
}

const systemUserName = "system.product-inventory"

// customerCtx is the context of a self-service request: the user is the customer's own id.
func customerCtx(customer string) context.Context {
	return context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, customer)
}

// assertNoRowNamesCustomer fails when any audit row of the products table has the customer as
// user_name or in its documents or statement text.
func assertNoRowNamesCustomer(t *testing.T, db *gorm.DB, customer string) {
	t.Helper()
	var n int
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE user_name = ?
		OR original_data::text LIKE ? OR new_data::text LIKE ? OR query LIKE ?`,
		customer, "%"+customer+"%", "%"+customer+"%", "%"+customer+"%").Scan(&n).Error)
	assert.Zero(t, n, "no audit row names the customer")
}

func ledgerHolds(t *testing.T, db *gorm.DB, customerID string) bool {
	t.Helper()
	var n int
	require.NoError(t, db.Raw(`SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys.CustomerRef(customerID)).Scan(&n).Error)
	return n == 1
}

func TestEraseCustomer_TombstonesTheProductsRedactsTheAuditAndWritesTheLedger(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	customer, other := "cust-"+uuid.NewString(), "cust-"+uuid.NewString()
	order := uuid.NewString()
	a, b := newProduct(order, "i1", customer, t0), newProduct(order, "i2", customer, t0)
	keep := newProduct(uuid.NewString(), "i1", other, t0)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "agent-7")
	require.NoError(t, repo.CreateProducts(ctx, []domain.Product{a, b, keep}))
	require.NoError(t, repo.TerminateProducts(ctx, customer, []string{b.ID}, t0.Add(time.Hour)))

	res, err := repo.EraseCustomer(ctx, customer)

	require.NoError(t, err)
	assert.EqualValues(t, 2, res.Products)
	assert.Positive(t, res.AuditRows)

	gotA, err := repo.GetProduct(ctx, a.ID)
	require.NoError(t, err)
	gotB, _ := repo.GetProduct(ctx, b.ID)
	assert.True(t, erasure.IsTombstoneID(gotA.CustomerID), "a tombstone owner, got %q", gotA.CustomerID)
	assert.Equal(t, gotA.CustomerID, gotB.CustomerID, "one tombstone id per erase")
	assert.NotEqual(t, customer, gotA.CustomerID)
	assert.Equal(t, domain.StatusTerminated, gotB.Status, "the rest of the record is kept")
	assert.Equal(t, order, gotA.OrderID)
	gotKeep, _ := repo.GetProduct(ctx, keep.ID)
	assert.Equal(t, other, gotKeep.CustomerID, "another customer is untouched")
	listed, total, err := repo.ListProducts(ctx, customer, 0, 10)
	require.NoError(t, err)
	assert.Zero(t, total)
	assert.Empty(t, listed, "the erased id finds nothing")

	assert.True(t, ledgerHolds(t, db, customer))
	assert.False(t, ledgerHolds(t, db, other))
	var refs []string
	require.NoError(t, db.Raw(`SELECT customer_ref FROM erased_customers`).Scan(&refs).Error)
	for _, r := range refs {
		assert.NotContains(t, r, customer, "the ledger holds the HMAC, never the id")
	}

	for _, id := range []string{a.ID, b.ID} {
		rows := auditRowsOf(t, db, id)
		require.NotEmpty(t, rows)
		assert.Equal(t, systemUserName, rows[len(rows)-1].UserName, "the erase itself is audited as the system")
		assert.Equal(t, "agent-7", rows[0].UserName, "who did the earlier writes stays")
		for _, r := range rows {
			for _, doc := range []*string{r.OriginalData, r.NewData} {
				if doc == nil {
					continue
				}
				assert.NotContains(t, *doc, customer, "no audit copy names the customer")
				assert.Contains(t, *doc, `"redacted": true`)
				assert.NotContains(t, *doc, "saga_id", "only whitelisted keys survive")
			}
			assert.Nil(t, r.Query, "the statement text is nulled")
		}
	}
	keepRows := auditRowsOf(t, db, keep.ID)
	require.NotEmpty(t, keepRows)
	assert.Contains(t, *keepRows[0].NewData, other, "another customer's audit rows are untouched")
}

func TestEraseCustomer_IsIdempotentAndAnUnknownCustomerIsNothingFound(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	customer := "cust-" + uuid.NewString()
	p := newProduct(uuid.NewString(), "i1", customer, t0)
	require.NoError(t, repo.CreateProducts(context.Background(), []domain.Product{p}))

	_, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)
	first, _ := repo.GetProduct(context.Background(), p.ID)

	again, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)
	assert.Zero(t, again.Products)
	assert.Zero(t, again.AuditRows)
	second, _ := repo.GetProduct(context.Background(), p.ID)
	assert.Equal(t, first.CustomerID, second.CustomerID, "a rerun creates no second tombstone id")

	unknown := "cust-" + uuid.NewString()
	res, err := repo.EraseCustomer(context.Background(), unknown)
	require.NoError(t, err)
	assert.Equal(t, domain.ErasureResult{}, res)
	assert.True(t, ledgerHolds(t, db, unknown), "an unknown customer is still in the ledger: a late event must not bring it back")
}

func TestEraseCustomer_Failures(t *testing.T) {
	for _, tc := range []struct{ name, kind, needle string }{
		{"user setting", "raw", "set_config"},
		{"lock", "raw", "pg_advisory_xact_lock"},
		{"products", "update", "products"},
		{"audit redaction", "row", "audit.redact_subject"},
		{"ledger", "raw", "INSERT INTO erased_customers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			repo := repository.NewRepository(db, testKeys)
			customer := "cust-" + uuid.NewString()
			p := newProduct(uuid.NewString(), "i1", customer, t0)
			require.NoError(t, repo.CreateProducts(context.Background(), []domain.Product{p}))
			failWhen(t, db, tc.kind, tc.needle)

			_, err := repo.EraseCustomer(context.Background(), customer)

			require.ErrorIs(t, err, errInjected)
			assert.Contains(t, err.Error(), "db erase customer failed")
			got, _ := repository.NewRepository(setupDB(t), testKeys).GetProduct(context.Background(), p.ID)
			assert.Equal(t, customer, got.CustomerID, "all or nothing: a failed erase changes nothing")
			assert.False(t, ledgerHolds(t, setupDB(t), customer))
		})
	}
}

func TestEraseCustomer_RedactionRefusesABlankId(t *testing.T) {
	_, err := repository.NewRepository(setupDB(t), testKeys).EraseCustomer(context.Background(), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the subject id is blank")
}

// A creation after the erase must not bring the id back: the products are kept under a tombstone owner.
func TestCreateProducts_AfterTheEraseStoresTheProductsUnderATombstoneOwner(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	customer := "cust-" + uuid.NewString()
	_, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)
	order := uuid.NewString()
	a, b := newProduct(order, "i1", customer, t0), newProduct(order, "i2", customer, t0)

	require.NoError(t, repo.CreateProducts(context.Background(), []domain.Product{a, b}))

	gotA, err := repo.GetProduct(context.Background(), a.ID)
	require.NoError(t, err)
	gotB, _ := repo.GetProduct(context.Background(), b.ID)
	assert.True(t, erasure.IsTombstoneID(gotA.CustomerID))
	assert.Equal(t, gotA.CustomerID, gotB.CustomerID)
	for _, id := range []string{a.ID, b.ID} {
		for _, r := range auditRowsOf(t, db, id) {
			require.NotNil(t, r.NewData)
			assert.NotContains(t, *r.NewData, customer, "the audit copy of the late write carries no customer id")
		}
	}
	_, total, _ := repo.ListProducts(context.Background(), customer, 0, 10)
	assert.Zero(t, total)
}

// The customer's own id in the context (a self-service deletion) must not reach the audit rows of
// the erase's UPDATE, nor of a late write.
func TestEraseCustomer_AuditsTheEraseAsTheSystemEvenForTheCustomersOwnId(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	customer := "cust-" + uuid.NewString()
	p := newProduct(uuid.NewString(), "i1", customer, t0)
	require.NoError(t, repo.CreateProducts(context.Background(), []domain.Product{p}))

	_, err := repo.EraseCustomer(customerCtx(customer), customer)

	require.NoError(t, err)
	rows := auditRowsOf(t, db, p.ID)
	require.Len(t, rows, 2)
	assert.Equal(t, systemUserName, rows[1].UserName)
	assertNoRowNamesCustomer(t, db, customer)
}

func TestCreateProducts_LateWriteIsAuditedAsTheSystem(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	customer := "cust-" + uuid.NewString()
	_, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)
	p := newProduct(uuid.NewString(), "i1", customer, t0)

	require.NoError(t, repo.CreateProducts(customerCtx(customer), []domain.Product{p}))

	rows := auditRowsOf(t, db, p.ID)
	require.Len(t, rows, 1)
	assert.Equal(t, systemUserName, rows[0].UserName)
	assertNoRowNamesCustomer(t, db, customer)
}

func TestTerminateProducts_LateWriteIsAuditedAsTheSystem(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	customer := "cust-" + uuid.NewString()
	p := newProduct(uuid.NewString(), "i1", customer, t0)
	require.NoError(t, repo.CreateProducts(context.Background(), []domain.Product{p}))
	_, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)

	require.NoError(t, repo.TerminateProducts(customerCtx(customer), customer, []string{p.ID}, t0.Add(time.Hour)))

	rows := auditRowsOf(t, db, p.ID)
	require.Len(t, rows, 3)
	assert.Equal(t, systemUserName, rows[2].UserName)
	assertNoRowNamesCustomer(t, db, customer)
}

func TestTerminateProducts_RefusalDoesNotNameTheCustomer(t *testing.T) {
	repo := repository.NewRepository(setupDB(t), testKeys)
	owner, stranger := "cust-"+uuid.NewString(), "cust-"+uuid.NewString()
	p := newProduct(uuid.NewString(), "i1", owner, t0)
	require.NoError(t, repo.CreateProducts(context.Background(), []domain.Product{p}))

	err := repo.TerminateProducts(context.Background(), stranger, []string{p.ID}, t0)

	require.ErrorIs(t, err, domain.ErrInvalidEvent)
	assert.NotContains(t, err.Error(), stranger)
	assert.NotContains(t, err.Error(), owner)
}

// failSecondSetConfig fails the second app.current_user the connection sets, the switch to the
// system user that follows the ledger check (the first is the context user, set at the start).
func failSecondSetConfig(t *testing.T, db *gorm.DB) {
	t.Helper()
	n := 0
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("fail:second-set-config", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "set_config") {
			if n++; n == 2 {
				_ = tx.AddError(errInjected)
			}
		}
	}))
}

func TestCreateAndTerminate_SwitchToTheSystemUserFailures(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	customer := "cust-" + uuid.NewString()
	_, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)
	failSecondSetConfig(t, db)
	err = repo.CreateProducts(context.Background(), []domain.Product{newProduct(uuid.NewString(), "i1", customer, t0)})
	assert.ErrorIs(t, err, errInjected)

	db2 := setupDB(t)
	repo2 := repository.NewRepository(db2, testKeys)
	_, err = repo2.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)
	failSecondSetConfig(t, db2)
	err = repo2.TerminateProducts(context.Background(), customer, []string{uuid.NewString()}, t0)
	assert.ErrorIs(t, err, errInjected)
}

func TestEraseCustomer_SystemUserSwitchFailure(t *testing.T) {
	db := setupDB(t)
	failWhen(t, db, "raw", "set_config")
	_, err := repository.NewRepository(db, testKeys).EraseCustomer(context.Background(), "cust-"+uuid.NewString())
	assert.ErrorIs(t, err, errInjected)
}

func TestCreateProducts_ForAnOwnerlessOrderChecksNoLedger(t *testing.T) {
	db := setupDB(t)
	failWhen(t, db, "raw", "erased_customers")
	p := newProduct(uuid.NewString(), "i1", "", t0)
	require.NoError(t, repository.NewRepository(db, testKeys).CreateProducts(context.Background(), []domain.Product{p}))
}

func TestCreateProducts_LedgerFailures(t *testing.T) {
	for needle, kind := range map[string]string{"pg_advisory_xact_lock": "raw", "SELECT EXISTS": "row"} {
		t.Run(needle, func(t *testing.T) {
			db := setupDB(t)
			failWhen(t, db, kind, needle)
			err := repository.NewRepository(db, testKeys).CreateProducts(context.Background(), []domain.Product{newProduct(uuid.NewString(), "i", "c", t0)})
			assert.ErrorIs(t, err, errInjected)
		})
	}
}

func TestTerminateProducts_LedgerFailures(t *testing.T) {
	for needle, kind := range map[string]string{"pg_advisory_xact_lock": "raw", "SELECT EXISTS": "row"} {
		t.Run(needle, func(t *testing.T) {
			db := setupDB(t)
			failWhen(t, db, kind, needle)
			err := repository.NewRepository(db, testKeys).TerminateProducts(context.Background(), "c", []string{uuid.NewString()}, t0)
			assert.ErrorIs(t, err, errInjected)
		})
	}
}

// After the erase the products carry tombstone owners, so the event's customer id cannot match
// them; the termination still ends them, but a product of another live customer stays refused.
func TestTerminateProducts_AfterTheEraseEndsTheAnonymisedProducts(t *testing.T) {
	repo := repository.NewRepository(setupDB(t), testKeys)
	customer, other := "cust-"+uuid.NewString(), "cust-"+uuid.NewString()
	mine := newProduct(uuid.NewString(), "i1", customer, t0)
	live := newProduct(uuid.NewString(), "i1", other, t0)
	require.NoError(t, repo.CreateProducts(context.Background(), []domain.Product{mine, live}))
	_, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)

	require.NoError(t, repo.TerminateProducts(context.Background(), customer, []string{mine.ID}, t0.Add(time.Hour)))
	got, _ := repo.GetProduct(context.Background(), mine.ID)
	assert.Equal(t, domain.StatusTerminated, got.Status)
	assert.True(t, erasure.IsTombstoneID(got.CustomerID), "still anonymous")

	err = repo.TerminateProducts(context.Background(), customer, []string{live.ID}, t0)
	assert.ErrorIs(t, err, domain.ErrInvalidEvent, "an erased customer cannot end another customer's product")
	got, _ = repo.GetProduct(context.Background(), live.ID)
	assert.Equal(t, domain.StatusCreated, got.Status)
}

// An erase and a creation of the same customer's products run at once: whichever order the lock
// gives them, no row may keep the erased id and no audit row may name it.
func TestEraseAndCreate_RaceLeavesNoTraceOfTheCustomer(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	for i := 0; i < 10; i++ {
		customer := "cust-" + uuid.NewString()
		p := newProduct(uuid.NewString(), "i1", customer, t0)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = repo.EraseCustomer(context.Background(), customer) }()
		go func() { defer wg.Done(); _ = repo.CreateProducts(context.Background(), []domain.Product{p}) }()
		wg.Wait()
		_, err := repo.EraseCustomer(context.Background(), customer) // the redelivery
		require.NoError(t, err)

		var n int
		require.NoError(t, db.Raw(`SELECT count(*) FROM products WHERE customer_id = ?`, customer).Scan(&n).Error)
		assert.Zero(t, n)
		require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE original_data->>'customer_id' = ? OR new_data->>'customer_id' = ?`, customer, customer).Scan(&n).Error)
		assert.Zero(t, n)
	}
}

// The committed migrations are the kit's rendering of its templates, so every service has the
// same SQL; a hand edit or a changed template shows here.
func TestMigrations000006And000007AreTheKitsTemplates(t *testing.T) {
	dir := filepath.Join("..", "..", "infrastructure", "postgres", "migrations")
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		return string(b)
	}
	up, down := erasure.LedgerMigration()
	assert.Equal(t, up, read("000006_erased_customers.up.sql"))
	assert.Equal(t, down, read("000006_erased_customers.down.sql"))
	auditUp, auditDown, err := erasure.AuditRedactMigration(auditRedactConfig())
	require.NoError(t, err)
	assert.Equal(t, auditUp, read("000007_audit_redact_subject.up.sql"))
	assert.Equal(t, auditDown, read("000007_audit_redact_subject.down.sql"))
}

// auditRedactConfig is what this service decides about the audit redaction: what a redacted
// products row keeps. 000007 renders it as is; 000008 renders it with the opt-in.
func auditRedactConfig() erasure.AuditRedactConfig {
	return erasure.AuditRedactConfig{
		AppRole: "CURRENT_USER",
		Tables: []erasure.AuditTable{{Name: "products", Keep: []string{
			"id", "order_id", "order_item_id", "offering_id", "quantity", "status", "created_at", "updated_at", "termination_date"}}},
	}
}

// 000008 re-creates audit.redact_subject with PseudonymiseActor (PERSONAL_DATA.md 4.8): the same
// whitelist rendered with the opt-in, as a new migration because 000007 is applied. Its down
// restores the body 000007 created, so it is 000007's up.
func TestMigration000008IsTheKitsTemplateWithTheOptIn(t *testing.T) {
	dir := filepath.Join("..", "..", "infrastructure", "postgres", "migrations")
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		return string(b)
	}
	cfg := auditRedactConfig()
	cfg.PseudonymiseActor = true
	up, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	assert.Equal(t, up, read("000008_audit_redact_pseudonymise_actor.up.sql"))
	assert.Contains(t, up, "PseudonymiseActor is on")
	assert.Equal(t, read("000007_audit_redact_subject.up.sql"), read("000008_audit_redact_pseudonymise_actor.down.sql"), "down restores the previous body")
}

// The whitelist keeps every column of products except the personal and linking ones.
func TestAuditWhitelistCoversTheNonPersonalColumns(t *testing.T) {
	db := setupDB(t)
	var cols []string
	require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = 'products' AND table_schema = 'public' ORDER BY ordinal_position`).Scan(&cols).Error)
	up, err := os.ReadFile(filepath.Join("..", "..", "infrastructure", "postgres", "migrations", "000007_audit_redact_subject.up.sql"))
	require.NoError(t, err)
	start := strings.Index(string(up), "$cfg$") + len("$cfg$")
	end := strings.Index(string(up)[start:], "$cfg$") + start
	var cfg map[string]struct {
		Keep []string `json:"keep"`
	}
	require.NoError(t, json.Unmarshal([]byte(string(up)[start:end]), &cfg))
	kept := map[string]bool{}
	for _, k := range cfg["products"].Keep {
		kept[k] = true
	}
	dropped := map[string]bool{"customer_id": true, "saga_id": true}
	for _, c := range cols {
		if dropped[c] {
			assert.False(t, kept[c], "%s must not be kept", c)
			continue
		}
		assert.True(t, kept[c] || c == "customer_id", "column %s is neither kept nor deliberately dropped: decide it", c)
	}
}

// 000006 and 000007 round-trip.
func TestMigrations000006And000007RoundTrip(t *testing.T) {
	url := freshDBURL(t, "pi_migration_erasure")
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openGorm(t, url)
	exists := func(q string) bool {
		var n int
		require.NoError(t, db.Raw(q).Scan(&n).Error)
		return n == 1
	}
	table := `SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`
	fn := `SELECT count(*) FROM pg_proc WHERE proname = 'redact_subject'`

	require.NoError(t, m.Migrate(5))
	assert.False(t, exists(table))
	require.NoError(t, m.Steps(1))
	assert.True(t, exists(table))
	require.NoError(t, m.Steps(1))
	assert.True(t, exists(fn))
	require.NoError(t, m.Steps(-1))
	assert.False(t, exists(fn))
	require.NoError(t, m.Steps(-1))
	assert.False(t, exists(table))
	require.NoError(t, m.Up())
	assert.True(t, exists(fn))
}

// The erase pseudonymises the audit user_name of the customer's own self-service writes
// (PERSONAL_DATA.md 4.8, owner decision 2026-12-29): the customer's pre-erase row gets the tombstone
// id, a staff name stays. The near-miss actor differs only in case and sits on a row that is found
// by its data: it is a different user, so its name stays (an exact match, not lower()).
func TestEraseCustomer_PseudonymisesTheCustomersOwnAuditUserNameAndKeepsOthers(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	customer := "cust-" + uuid.NewString()
	nearMiss := strings.ToUpper(customer)
	require.NotEqual(t, customer, nearMiss)

	products := map[string]domain.Product{} // the actor the row was written as -> the product
	for _, actor := range []string{customer, "staff.bob", nearMiss} {
		p := newProduct(uuid.NewString(), "i1", customer, t0)
		ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, actor)
		require.NoError(t, repo.CreateProducts(ctx, []domain.Product{p}))
		products[actor] = p
	}
	userName := func(actor string) string {
		var u string
		require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'products' AND action = 'I' AND new_data->>'id' = ?`,
			products[actor].ID).Scan(&u).Error)
		return u
	}
	require.Equal(t, customer, userName(customer), "the fixture wrote the row as the customer")

	_, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)

	got, err := repo.GetProduct(context.Background(), products[customer].ID)
	require.NoError(t, err)
	require.True(t, erasure.IsTombstoneID(got.CustomerID), got.CustomerID)
	assert.Equal(t, got.CustomerID, userName(customer), "the customer's own write names the tombstone")
	assert.Equal(t, "staff.bob", userName("staff.bob"), "staff on the customer's product stays")
	assert.Equal(t, nearMiss, userName(nearMiss), "a name that differs in case is another user")
	var n int
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer).Scan(&n).Error)
	assert.Zero(t, n)
}

// The actor is canonicalised when recorded (audituser.FromContext): a uuid customer id that reached the
// service in upper case, braced or unhyphenated is audited lower case and hyphenated, so the erase's
// exact audit.user_name match pseudonymises it; a non-uuid actor is recorded as given.
func TestAuditActor_AUuidCustomerInAnyFormIsPseudonymisedOnErase(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	customer := uuid.NewString()
	for name, actor := range map[string]string{
		"upper case": strings.ToUpper(customer), "braced": "{" + customer + "}", "unhyphenated": strings.ReplaceAll(customer, "-", ""),
	} {
		p := newProduct(uuid.NewString(), "i1", customer, t0)
		ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, actor)
		require.NoError(t, repo.CreateProducts(ctx, []domain.Product{p}), name)
		var u string
		require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'products' AND action = 'I' AND new_data->>'id' = ?`, p.ID).Scan(&u).Error)
		assert.Equal(t, customer, u, name)
	}
	_, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)
	var n int
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer).Scan(&n).Error)
	assert.Zero(t, n)
}
