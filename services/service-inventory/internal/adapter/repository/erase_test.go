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
	"tmf/services/service-inventory/internal/adapter/repository"
	"tmf/services/service-inventory/internal/core/domain"
)

// auditRow is one audit.logged_actions row of the services table.
type auditRow struct {
	Action       string
	UserName     string
	OriginalData *string
	NewData      *string
	Query        *string
}

// auditRowsOf returns the audit rows of the services table that name the service id, read with the
// connection of the test (the application role has no privilege on the audit table).
func auditRowsOf(t *testing.T, db *gorm.DB, serviceID string) []auditRow {
	t.Helper()
	var rows []auditRow
	require.NoError(t, db.Raw(`SELECT action, user_name, original_data::text AS original_data, new_data::text AS new_data, query
		FROM audit.logged_actions WHERE table_name = 'services'
		AND (original_data->>'id' = ? OR new_data->>'id' = ?) ORDER BY action_tstamp_clk`, serviceID, serviceID).Scan(&rows).Error)
	return rows
}

const systemUserName = "system.service-inventory"

// customerCtx is the context of a self-service request: the user is the customer's own id.
func customerCtx(customer string) context.Context {
	return context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, customer)
}

// assertNoRowNamesCustomer fails when any audit row has the customer as user_name or in its
// documents or statement text.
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

func TestEraseCustomer_TombstonesTheServicesRedactsTheAuditAndWritesTheLedger(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	customer, other := "cust-"+uuid.NewString(), "cust-"+uuid.NewString()
	order := uuid.NewString()
	active := newService(order, "i1", customer, domain.StateActive, t0)
	ended := newService(order, "i2", customer, domain.StateActive, t0)
	keep := newService(uuid.NewString(), "i1", other, domain.StateActive, t0)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "agent-7")
	require.NoError(t, repo.CreateServices(ctx, []domain.Service{active, ended, keep}))
	_, err := repo.TerminateServices(ctx, []domain.Target{{ProductOrderID: ended.ProductOrderID, ServiceOrderItemID: "i2"}}, t0.Add(time.Hour))
	require.NoError(t, err)

	res, err := repo.EraseCustomer(ctx, customer)

	require.NoError(t, err)
	assert.EqualValues(t, 2, res.Services, "an active service is anonymised too, not deleted")
	assert.Positive(t, res.AuditRows)

	gotA, err := repo.GetService(ctx, active.ID)
	require.NoError(t, err)
	gotB, _ := repo.GetService(ctx, ended.ID)
	assert.True(t, erasure.IsTombstoneID(gotA.CustomerID), "a tombstone owner, got %q", gotA.CustomerID)
	assert.Equal(t, gotA.CustomerID, gotB.CustomerID, "one tombstone id per erase")
	assert.NotEqual(t, customer, gotA.CustomerID)
	assert.Equal(t, domain.StateActive, gotA.State, "the network resource still exists: the state is kept")
	assert.Equal(t, domain.StateTerminated, gotB.State)
	assert.Equal(t, order, gotA.ServiceOrderID)
	gotKeep, _ := repo.GetService(ctx, keep.ID)
	assert.Equal(t, other, gotKeep.CustomerID, "another customer is untouched")
	listed, total, err := repo.ListServices(ctx, domain.Filter{CustomerID: customer}, 0, 10)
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

	for _, id := range []string{active.ID, ended.ID} {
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
	s := newService(uuid.NewString(), "i1", customer, domain.StateActive, t0)
	require.NoError(t, repo.CreateServices(context.Background(), []domain.Service{s}))

	_, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)
	first, _ := repo.GetService(context.Background(), s.ID)

	again, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)
	assert.Zero(t, again.Services)
	assert.Zero(t, again.AuditRows)
	second, _ := repo.GetService(context.Background(), s.ID)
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
		{"services", "update", "services"},
		{"audit redaction", "row", "audit.redact_subject"},
		{"ledger", "raw", "INSERT INTO erased_customers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupDB(t)
			repo := repository.NewRepository(db, testKeys)
			customer := "cust-" + uuid.NewString()
			s := newService(uuid.NewString(), "i1", customer, domain.StateActive, t0)
			require.NoError(t, repo.CreateServices(context.Background(), []domain.Service{s}))
			failWhen(t, db, tc.kind, tc.needle)

			_, err := repo.EraseCustomer(context.Background(), customer)

			require.ErrorIs(t, err, errInjected)
			assert.Contains(t, err.Error(), "db erase customer failed")
			got, _ := repository.NewRepository(setupDB(t), testKeys).GetService(context.Background(), s.ID)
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

// A creation after the erase must not bring the id back: the services are kept under a tombstone owner.
func TestCreateServices_AfterTheEraseStoresTheServicesUnderATombstoneOwner(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	customer := "cust-" + uuid.NewString()
	_, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)
	order := uuid.NewString()
	a, b := newService(order, "i1", customer, domain.StateActive, t0), newService(order, "i2", customer, domain.StateActive, t0)

	require.NoError(t, repo.CreateServices(context.Background(), []domain.Service{a, b}))

	gotA, err := repo.GetService(context.Background(), a.ID)
	require.NoError(t, err)
	gotB, _ := repo.GetService(context.Background(), b.ID)
	assert.True(t, erasure.IsTombstoneID(gotA.CustomerID))
	assert.Equal(t, gotA.CustomerID, gotB.CustomerID)
	assert.Equal(t, domain.StateActive, gotA.State, "the service is still created and active")
	for _, id := range []string{a.ID, b.ID} {
		for _, r := range auditRowsOf(t, db, id) {
			require.NotNil(t, r.NewData)
			assert.NotContains(t, *r.NewData, customer, "the audit copy of the late write carries no customer id")
		}
	}
	_, total, _ := repo.ListServices(context.Background(), domain.Filter{CustomerID: customer}, 0, 10)
	assert.Zero(t, total)
}

// The customer's own id in the context (a self-service deletion) must not reach the audit rows of
// the erase's UPDATE, nor of a late write.
func TestEraseCustomer_AuditsTheEraseAsTheSystemEvenForTheCustomersOwnId(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	customer := "cust-" + uuid.NewString()
	s := newService(uuid.NewString(), "i1", customer, domain.StateActive, t0)
	require.NoError(t, repo.CreateServices(context.Background(), []domain.Service{s}))

	_, err := repo.EraseCustomer(customerCtx(customer), customer)

	require.NoError(t, err)
	rows := auditRowsOf(t, db, s.ID)
	require.Len(t, rows, 2)
	assert.Equal(t, systemUserName, rows[1].UserName)
	assertNoRowNamesCustomer(t, db, customer)
}

func TestCreateServices_LateWriteIsAuditedAsTheSystem(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	customer := "cust-" + uuid.NewString()
	_, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)
	s := newService(uuid.NewString(), "i1", customer, domain.StateActive, t0)

	require.NoError(t, repo.CreateServices(customerCtx(customer), []domain.Service{s}))

	rows := auditRowsOf(t, db, s.ID)
	require.Len(t, rows, 1)
	assert.Equal(t, systemUserName, rows[0].UserName)
	assertNoRowNamesCustomer(t, db, customer)
}

// A late creation of an erased customer's service whose product order was cancelled meanwhile is
// born terminated, and that second write is audited as the system as well.
func TestCreateServices_LateWriteBornTerminatedIsAuditedAsTheSystem(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	customer := "cust-" + uuid.NewString()
	_, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)
	s := newService(uuid.NewString(), "i1", customer, domain.StateActive, t0)
	_, err = repo.TerminateForProductOrder(context.Background(), s.ProductOrderID, t0)
	require.NoError(t, err)

	require.NoError(t, repo.CreateServices(customerCtx(customer), []domain.Service{s}))

	got, _ := repo.GetService(context.Background(), s.ID)
	assert.Equal(t, domain.StateTerminated, got.State)
	assert.True(t, erasure.IsTombstoneID(got.CustomerID))
	for _, r := range auditRowsOf(t, db, s.ID) {
		assert.Equal(t, systemUserName, r.UserName)
	}
	assertNoRowNamesCustomer(t, db, customer)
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

func TestCreateServices_SwitchToTheSystemUserFailure(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	customer := "cust-" + uuid.NewString()
	_, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)
	failSecondSetConfig(t, db)

	err = repo.CreateServices(context.Background(), []domain.Service{newService(uuid.NewString(), "i1", customer, domain.StateActive, t0)})

	assert.ErrorIs(t, err, errInjected)
}

func TestEraseCustomer_SystemUserSwitchFailure(t *testing.T) {
	db := setupDB(t)
	failWhen(t, db, "raw", "set_config")
	_, err := repository.NewRepository(db, testKeys).EraseCustomer(context.Background(), "cust-"+uuid.NewString())
	assert.ErrorIs(t, err, errInjected)
}

func TestCreateServices_ForAnOwnerlessOrderChecksNoLedger(t *testing.T) {
	db := setupDB(t)
	failWhen(t, db, "raw", "erased_customers")
	s := newService(uuid.NewString(), "i1", "", domain.StateActive, t0)
	require.NoError(t, repository.NewRepository(db, testKeys).CreateServices(context.Background(), []domain.Service{s}))
}

func TestCreateServices_LedgerFailures(t *testing.T) {
	for needle, kind := range map[string]string{"pg_advisory_xact_lock": "raw", "SELECT EXISTS": "row"} {
		t.Run(needle, func(t *testing.T) {
			db := setupDB(t)
			failWhen(t, db, kind, needle)
			err := repository.NewRepository(db, testKeys).CreateServices(context.Background(), []domain.Service{newService(uuid.NewString(), "i", "c", domain.StateActive, t0)})
			assert.ErrorIs(t, err, errInjected)
		})
	}
}

// Terminating the services of a product order names no customer, so an erased customer's services
// are ended like any other and need no ledger.
func TestTerminate_AfterTheEraseStillEndsTheAnonymisedServices(t *testing.T) {
	repo := repository.NewRepository(setupDB(t), testKeys)
	customer := "cust-" + uuid.NewString()
	s := newService(uuid.NewString(), "i1", customer, domain.StateActive, t0)
	require.NoError(t, repo.CreateServices(context.Background(), []domain.Service{s}))
	_, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)

	n, err := repo.TerminateForProductOrder(context.Background(), s.ProductOrderID, t0.Add(time.Hour))

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	got, _ := repo.GetService(context.Background(), s.ID)
	assert.Equal(t, domain.StateTerminated, got.State)
	assert.True(t, erasure.IsTombstoneID(got.CustomerID), "still anonymous")
}

// An erase and a creation of the same customer's services run at once: whichever order the lock
// gives them, no row may keep the erased id and no audit row may name it.
func TestEraseAndCreate_RaceLeavesNoTraceOfTheCustomer(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db, testKeys)
	for i := 0; i < 10; i++ {
		customer := "cust-" + uuid.NewString()
		s := newService(uuid.NewString(), "i1", customer, domain.StateActive, t0)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); _, _ = repo.EraseCustomer(context.Background(), customer) }()
		go func() { defer wg.Done(); _ = repo.CreateServices(context.Background(), []domain.Service{s}) }()
		wg.Wait()
		_, err := repo.EraseCustomer(context.Background(), customer) // the redelivery
		require.NoError(t, err)

		var n int
		require.NoError(t, db.Raw(`SELECT count(*) FROM services WHERE customer_id = ?`, customer).Scan(&n).Error)
		assert.Zero(t, n)
		require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE original_data->>'customer_id' = ? OR new_data->>'customer_id' = ?`, customer, customer).Scan(&n).Error)
		assert.Zero(t, n)
	}
}

// lockTimeout is the first statement of every migration that locks a table (docs/architecture/MIGRATIONS.md
// s.3 and s.5 item 5). Files that only run CREATE OR REPLACE FUNCTION plus GRANT, and single-statement
// CREATE INDEX CONCURRENTLY files, are exempt. The function-only files 000006 and 000010 carry the prefix
// anyway: it is harmless there, and the applied 000006 cannot change (its checksum is recorded).
const lockTimeout = "SET LOCAL lock_timeout = '5s';\n"

func readMigration(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "infrastructure", "postgres", "migrations", name))
	require.NoError(t, err)
	return string(b)
}

// auditRedactConfig is what this service decides about the audit redaction: what a redacted
// services row keeps, and the opt-in to the actor pseudonymisation (PERSONAL_DATA.md 4.8).
func auditRedactConfig() erasure.AuditRedactConfig {
	return erasure.AuditRedactConfig{
		AppRole: "CURRENT_USER", PseudonymiseActor: true,
		Tables: []erasure.AuditTable{{Name: "services", Keep: []string{
			"id", "service_order_id", "service_order_item_id", "product_order_id", "specification_id", "state", "created_at", "updated_at"}}},
	}
}

// The committed migrations are the kit's rendering of its templates behind the lock timeout, so
// every service has the same SQL; a hand edit or a changed template shows here.
func TestMigrations000005And000006AreTheKitsTemplates(t *testing.T) {
	up, down := erasure.LedgerMigration()
	assert.Equal(t, lockTimeout+up, readMigration(t, "000005_erased_customers.up.sql"))
	assert.Equal(t, lockTimeout+down, readMigration(t, "000005_erased_customers.down.sql"))
	auditUp, auditDown, err := erasure.AuditRedactMigration(auditRedactConfig())
	require.NoError(t, err)
	assert.Equal(t, lockTimeout+auditUp, readMigration(t, "000006_audit_redact_subject.up.sql"))
	assert.Equal(t, lockTimeout+auditDown, readMigration(t, "000006_audit_redact_subject.down.sql"))
	assert.Contains(t, auditUp, "PseudonymiseActor is on")
}

// The whitelist keeps every column of services except the personal and linking ones.
func TestAuditWhitelistCoversTheNonPersonalColumns(t *testing.T) {
	db := setupDB(t)
	var cols []string
	require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = 'services' AND table_schema = 'public' ORDER BY ordinal_position`).Scan(&cols).Error)
	up := readMigration(t, "000006_audit_redact_subject.up.sql")
	start := strings.Index(up, "$cfg$") + len("$cfg$")
	end := strings.Index(up[start:], "$cfg$") + start
	var cfg map[string]struct {
		Keep []string `json:"keep"`
	}
	require.NoError(t, json.Unmarshal([]byte(up[start:end]), &cfg))
	kept := map[string]bool{}
	for _, k := range cfg["services"].Keep {
		kept[k] = true
	}
	dropped := map[string]bool{"customer_id": true, "saga_id": true}
	for _, c := range cols {
		if dropped[c] {
			assert.False(t, kept[c], "%s must not be kept", c)
			continue
		}
		assert.True(t, kept[c], "column %s is neither kept nor deliberately dropped: decide it", c)
	}
}

// 000005 and 000006 round-trip.
func TestMigrations000005And000006RoundTrip(t *testing.T) {
	url := freshDBURL(t, "si_migration_erasure")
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

	require.NoError(t, m.Migrate(4))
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

	services := map[string]domain.Service{} // the actor the row was written as -> the service
	for _, actor := range []string{customer, "staff.bob", nearMiss} {
		s := newService(uuid.NewString(), "i1", customer, domain.StateActive, t0)
		require.NoError(t, repo.CreateServices(customerCtx(actor), []domain.Service{s}))
		services[actor] = s
	}
	userName := func(actor string) string {
		var u string
		require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'services' AND action = 'I' AND new_data->>'id' = ?`,
			services[actor].ID).Scan(&u).Error)
		return u
	}
	require.Equal(t, customer, userName(customer), "the fixture wrote the row as the customer")

	_, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)

	got, err := repo.GetService(context.Background(), services[customer].ID)
	require.NoError(t, err)
	require.True(t, erasure.IsTombstoneID(got.CustomerID), got.CustomerID)
	assert.Equal(t, got.CustomerID, userName(customer), "the customer's own write names the tombstone")
	assert.Equal(t, "staff.bob", userName("staff.bob"), "staff on the customer's service stays")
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
		s := newService(uuid.NewString(), "i1", customer, domain.StateActive, t0)
		require.NoError(t, repo.CreateServices(customerCtx(actor), []domain.Service{s}), name)
		var u string
		require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'services' AND action = 'I' AND new_data->>'id' = ?`, s.ID).Scan(&u).Error)
		assert.Equal(t, customer, u, name)
	}
	_, err := repo.EraseCustomer(context.Background(), customer)
	require.NoError(t, err)
	var n int
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer).Scan(&n).Error)
	assert.Zero(t, n)
}
