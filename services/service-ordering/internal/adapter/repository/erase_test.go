package repository_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/source/file" // file:// migrations for the round trip
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/core/domain"
)

const (
	lockTimeout = "SET LOCAL lock_timeout = '5s';\n\n"
	upperID     = "0A1B2C3D-0000-4000-8000-ABCDEF012345"
	lowerID     = "0a1b2c3d-0000-4000-8000-abcdef012345"
	placeID     = "place-77-main-street"
)

var testKeys = func() *erasure.Keys {
	keys, err := erasure.LoadConsumerKeys(func(k string) string {
		if k == erasure.EnvAppEnv {
			return "test"
		}
		return ""
	})
	if err != nil {
		panic(err)
	}
	return keys
}()

func readMigration(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("migrations/" + name)
	require.NoError(t, err)
	return string(b)
}

// auditRedactConfig is what this service decides about the audit redaction.
func auditRedactConfig() erasure.AuditRedactConfig {
	return erasure.AuditRedactConfig{AppRole: "CURRENT_USER", PseudonymiseActor: true, Tables: []erasure.AuditTable{
		{Name: "service_orders", Keep: []string{"id", "external_id", "order_id", "saga_id", "state", "created_at", "updated_at", "started_at", "completed_at", "cancelled_at"}},
		{Name: "service_order_items", IDKeys: []string{"service_order_id"}, Keep: []string{"item_id", "position", "action", "product_order_item_id", "offering_id", "specification_id", "specification_type", "terminates_order_id", "terminates_item_id", "state"}},
	}}
}

// The committed migrations are the kit's rendering of its templates behind the lock timeout.
func TestMigrations000010And000011AreTheKitsTemplates(t *testing.T) {
	up, down := erasure.LedgerMigration()
	assert.Equal(t, lockTimeout+up, readMigration(t, "000010_erased_customers.up.sql"))
	assert.Equal(t, lockTimeout+down, strings.SplitN(readMigration(t, "000010_erased_customers.down.sql"), "\n", 2)[1])
	assert.True(t, strings.HasPrefix(readMigration(t, "000010_erased_customers.down.sql"), "-- LOSSY:"))
	auditUp, auditDown, err := erasure.AuditRedactMigration(auditRedactConfig())
	require.NoError(t, err)
	assert.Equal(t, lockTimeout+auditUp, readMigration(t, "000011_audit_redact_subject.up.sql"))
	assert.Equal(t, lockTimeout+auditDown, readMigration(t, "000011_audit_redact_subject.down.sql"))
	assert.Contains(t, auditUp, "PseudonymiseActor is on")
}

// Every column of the two tables is either kept in a redacted audit row or deliberately dropped.
func TestAuditWhitelistCoversTheNonPersonalColumns(t *testing.T) {
	db := newDB(t)
	up := readMigration(t, "000011_audit_redact_subject.up.sql")
	start := strings.Index(up, "$cfg$") + len("$cfg$")
	end := strings.Index(up[start:], "$cfg$") + start
	var cfg map[string]struct {
		Keep []string `json:"keep"`
	}
	require.NoError(t, json.Unmarshal([]byte(up[start:end]), &cfg))
	dropped := map[string]map[string]bool{
		"service_orders":      {"customer_id": true, "reason": true, "cancellation_reason": true},
		"service_order_items": {"service_order_id": true, "characteristics": true, "relationships": true},
	}
	for table, drop := range dropped {
		var cols []string
		require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = ? AND table_schema = 'public' ORDER BY ordinal_position`, table).Scan(&cols).Error)
		kept := map[string]bool{}
		for _, k := range cfg[table].Keep {
			kept[k] = true
		}
		for _, c := range cols {
			if drop[c] {
				assert.False(t, kept[c], "%s.%s must not be kept", table, c)
				continue
			}
			assert.True(t, kept[c], "column %s.%s is neither kept nor deliberately dropped: decide it", table, c)
		}
	}
}

func TestMigrations000010And000011RoundTrip(t *testing.T) {
	url := newDatabaseURL(t)
	m, err := migrate.New("file://migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	db := openDB(t, url)
	exists := func(q string) bool {
		var n int
		require.NoError(t, db.Raw(q).Scan(&n).Error)
		return n == 1
	}
	table := `SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`
	fn := `SELECT count(*) FROM pg_proc WHERE proname = 'redact_subject'`
	require.NoError(t, m.Migrate(9))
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

type eraseFixture struct {
	fixture
	er *repository.ErasureRepo
}

func newEraseFixture(t *testing.T) eraseFixture {
	f := newFixture(t)
	return eraseFixture{fixture: f, er: repository.NewErasureRepo(f.db, testKeys, 7*24*time.Hour)}
}

// runAs runs fn in a transaction whose acting user is user.
func (f eraseFixture) runAs(t *testing.T, user string, fn func(ctx context.Context) error) error {
	t.Helper()
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, user)
	return repository.NewTransactionManager(f.db).Run(ctx, fn)
}

// order stores an order of the customer whose first item carries the place id, written by user.
func (f eraseFixture) order(t *testing.T, external, customer, user string) domain.Order {
	t.Helper()
	place := placeID
	if customer == "cust-other" {
		place = "place-of-another-customer"
	}
	r := request(external)
	r.CustomerID = customer
	r.Items[0].Characteristics = append(r.Items[0].Characteristics, domain.Characteristic{Name: "SiteID", Value: place})
	o := domain.NewOrder(r, t0)
	require.NoError(t, f.runAs(t, user, func(ctx context.Context) error {
		_, _, err := f.repo.CreateOrder(ctx, o)
		return err
	}))
	return o
}

// outboxRow inserts an outbox row.
func (f eraseFixture) outboxRow(t *testing.T, key, payload, status string) string {
	t.Helper()
	m := repository.OutboxEventModel{
		RoutingKey: key, Payload: []byte(payload), Headers: []byte(`{"X-User-ID":"someone","X-Correlation-ID":"corr-1"}`),
		Status: repository.OutboxEventStatus(status),
	}
	require.NoError(t, f.db.Create(&m).Error)
	return m.ID
}

func (f eraseFixture) erase(t *testing.T, ids ...string) (domain.ErasureResult, error) {
	t.Helper()
	var res domain.ErasureResult
	err := f.runAs(t, "system.service-ordering", func(ctx context.Context) error {
		var err error
		res, err = f.er.Erase(ctx, ids, erasure.NewTombstoneID())
		return err
	})
	return res, err
}

func (f eraseFixture) outboxOf(t *testing.T, id string) repository.OutboxEventModel {
	t.Helper()
	var m repository.OutboxEventModel
	require.NoError(t, f.db.First(&m, "id = ?", id).Error)
	return m
}

func (f eraseFixture) count(t *testing.T, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, f.db.Raw(sql, args...).Scan(&n).Error)
	return n
}

func TestErase_AnonymisesOrdersStripsThePlaceRedactsAuditAndScrubsTheOutbox(t *testing.T) {
	f := newEraseFixture(t)
	customer := "cust-" + lowerID
	mine := f.order(t, "ext-1", customer, customer) // the customer's own self-service write
	second := f.order(t, "ext-2", customer, "staff-1")
	other := f.order(t, "ext-3", "cust-other", "staff-1")
	orderEvt := `{"serviceOrder":{"id":"` + mine.ID + `","customerId":"` + customer + `"}}`
	cmd := `{"externalId":"` + mine.ID + `:i1.2","serviceOrderId":"` + mine.ID + `","serviceCharacteristic":[{"name":"SiteID","value":"` + placeID + `"}]}`
	resCmd := `{"externalId":"` + second.ID + `:i1.2"}`
	resCancel := `{"resourceOrder":{"externalId":"` + second.ID + `:i1.2"}}`
	alert := `{"serviceOrderJeopardyAlert":{"serviceOrder":{"id":"` + second.ID + `"}}}`
	pending := f.outboxRow(t, domain.EvtServiceOrderStateChanged, orderEvt, "PENDING")
	published := f.outboxRow(t, domain.CmdServiceActivationCreate, cmd, "PUBLISHED")
	failed := f.outboxRow(t, domain.CmdResourceOrderCreate, resCmd, "FAILED")
	cancel := f.outboxRow(t, domain.CmdResourceOrderCancel, resCancel, "PENDING")
	jeopardy := f.outboxRow(t, domain.EvtServiceOrderJeopardyAlert, alert, "PENDING")
	foreign := f.outboxRow(t, domain.EvtServiceOrderStateChanged, `{"serviceOrder":{"id":"`+other.ID+`","customerId":"cust-other"}}`, "PENDING")

	res, err := f.erase(t, customer)

	require.NoError(t, err)
	assert.EqualValues(t, 2, res.Orders)
	assert.EqualValues(t, 2, res.Items, "one item of each order held the place id")
	assert.EqualValues(t, 5, res.OutboxRows)
	assert.Positive(t, res.AuditRows)
	for _, o := range []domain.Order{mine, second} {
		got, err := f.repo.FindOrder(context.Background(), domain.OrderRef{ID: o.ID}, false)
		require.NoError(t, err)
		assert.True(t, got.IsAnonymised())
		assert.Equal(t, []domain.Characteristic{{Name: "ProfileID", Value: "PROFILE_1G_GOLD"}, {Name: "QoS", Value: "BE"}}, got.Items[0].Characteristics,
			"only the place id went, in order")
		assert.Equal(t, o.ExternalID, got.ExternalID)
		assert.Equal(t, o.State, got.State)
	}
	kept, err := f.repo.FindOrder(context.Background(), domain.OrderRef{ID: other.ID}, false)
	require.NoError(t, err)
	assert.Equal(t, "cust-other", kept.CustomerID)
	assert.Len(t, kept.Items[0].Characteristics, 3, "another customer's order keeps its place")
	assert.Positive(t, f.count(t, `SELECT count(*) FROM audit.logged_actions WHERE new_data::text LIKE '%place-of-another-customer%'`), "and its audit rows")

	for _, id := range []string{pending, failed, cancel, jeopardy} {
		m := f.outboxOf(t, id)
		assert.Equal(t, repository.StatusDead, m.Status, "a row that was waiting is never relayed")
		assert.JSONEq(t, `{"redacted":true}`, string(m.Payload))
		assert.Nil(t, m.Headers)
	}
	m := f.outboxOf(t, published)
	assert.Equal(t, repository.StatusPublished, m.Status)
	assert.JSONEq(t, `{"redacted":true}`, string(m.Payload))
	assert.Nil(t, m.Headers)
	assert.Contains(t, string(f.outboxOf(t, foreign).Payload), "cust-other")
	assert.NotNil(t, f.outboxOf(t, foreign).Headers)

	// Nothing of the customer or the place is left in the audit copies.
	assert.Zero(t, f.count(t, `SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE ? OR new_data::text LIKE ? OR original_data::text LIKE ? OR new_data::text LIKE ? OR user_name = ? OR query LIKE ?`,
		"%"+customer+"%", "%"+customer+"%", "%"+placeID+"%", "%"+placeID+"%", customer, "%"+customer+"%"))
	assert.Positive(t, f.count(t, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'service_order_items' AND new_data->>'redacted' = 'true' AND new_data ? 'specification_id'`))
	assert.Positive(t, f.count(t, `SELECT count(*) FROM audit.logged_actions WHERE user_name LIKE 'erased-%'`), "the customer's own writes carry the tombstone as actor")
	assert.Positive(t, f.count(t, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'staff-1'`), "a staff name stays")
	assert.Positive(t, f.count(t, `SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE '%cust-other%' OR new_data::text LIKE '%cust-other%'`), "another customer's audit rows stay")
}

func TestErase_ASecondRunFindsNothing(t *testing.T) {
	f := newEraseFixture(t)
	f.order(t, "ext-1", "cust-1", "staff-1")
	first, err := f.erase(t, "cust-1")
	require.NoError(t, err)
	require.True(t, first.Found())

	again, err := f.erase(t, "cust-1")

	require.NoError(t, err)
	assert.False(t, again.Found(), "%+v", again)
}

func TestErase_AnUnknownCustomerFindsNothing(t *testing.T) {
	f := newEraseFixture(t)
	res, err := f.erase(t, "nobody")
	require.NoError(t, err)
	assert.False(t, res.Found())
}

func TestErase_FindsTheOrdersOfEveryFormOfTheID(t *testing.T) {
	f := newEraseFixture(t)
	old := f.order(t, "ext-1", upperID, "staff-1") // written before the id was canonicalised
	cur := f.order(t, "ext-2", lowerID, "staff-1")

	res, err := f.erase(t, lowerID, upperID)

	require.NoError(t, err)
	assert.EqualValues(t, 2, res.Orders)
	for _, o := range []domain.Order{old, cur} {
		got, err := f.repo.FindOrder(context.Background(), domain.OrderRef{ID: o.ID}, false)
		require.NoError(t, err)
		assert.True(t, got.IsAnonymised())
	}
}

// Orders stored before the id was canonicalised hold any form of the uuid; the erase finds them
// by the canonical id alone, with their outbox rows and audit copies.
func TestErase_FindsTheStoredFormsOfAUUIDWhateverFormTheEventNames(t *testing.T) {
	f := newEraseFixture(t)
	forms := []string{upperID, "{" + lowerID + "}", strings.ReplaceAll(lowerID, "-", ""), "urn:uuid:" + upperID, lowerID}
	var orders []domain.Order
	var rows []string
	for i, form := range forms {
		o := f.order(t, "ext-"+string(rune('a'+i)), form, "staff-1")
		orders = append(orders, o)
		rows = append(rows, f.outboxRow(t, domain.EvtServiceOrderStateChanged, `{"serviceOrder":{"id":"`+o.ID+`","customerId":"`+form+`"}}`, "PENDING"))
	}
	other := f.order(t, "ext-other", "0a1b2c3d-0000-4000-8000-000000000001", "staff-1")

	res, err := f.erase(t, lowerID)

	require.NoError(t, err)
	assert.EqualValues(t, len(forms), res.Orders)
	assert.EqualValues(t, len(forms), res.OutboxRows)
	for i, o := range orders {
		got, err := f.repo.FindOrder(context.Background(), domain.OrderRef{ID: o.ID}, false)
		require.NoError(t, err)
		assert.True(t, got.IsAnonymised(), forms[i])
		assert.Equal(t, repository.StatusDead, f.outboxOf(t, rows[i]).Status)
	}
	kept, err := f.repo.FindOrder(context.Background(), domain.OrderRef{ID: other.ID}, false)
	require.NoError(t, err)
	assert.False(t, kept.IsAnonymised(), "another customer's uuid is left alone")
	assert.Zero(t, f.count(t, `SELECT count(*) FROM audit.logged_actions WHERE original_data::text ILIKE ? OR new_data::text ILIKE ?`,
		"%"+strings.ReplaceAll(lowerID, "-", "%")+"%", "%"+strings.ReplaceAll(lowerID, "-", "%")+"%"), "nothing of any form is left in the audit copies")
}

func TestErase_TheLookupOfTheStoredFormsFailingIsReturned(t *testing.T) {
	f := newEraseFixture(t)
	f.order(t, "ext-1", upperID, "staff-1")
	boom := failSQL(f.db, "regexp_replace")
	_, err := f.erase(t, lowerID)
	assert.ErrorIs(t, err, boom)
	assert.EqualValues(t, 1, f.count(t, `SELECT count(*) FROM service_orders WHERE customer_id = ?`, upperID))
}

func TestErase_KeepsTheRowsTheMatchLeavesAlone(t *testing.T) {
	f := newEraseFixture(t)
	mine := f.order(t, "ext-1", "cust-1", "staff-1")
	confirmation := f.outboxRow(t, erasure.ConfirmationRoutingKey, `{"customerRef":"abc"}`, "PENDING")
	unrelated := f.outboxRow(t, domain.EvtServiceOrderStateChanged, `{"serviceOrder":{"id":"`+mine.ID+`x"}}`, "PENDING")

	_, err := f.erase(t, "cust-1")

	require.NoError(t, err)
	assert.Equal(t, repository.StatusPending, f.outboxOf(t, confirmation).Status)
	assert.Equal(t, repository.StatusPending, f.outboxOf(t, unrelated).Status)
}

func TestErase_RunsOnlyInATransaction(t *testing.T) {
	f := newEraseFixture(t)
	ctx := context.Background()
	_, err := f.er.Erase(ctx, []string{"c"}, "erased-x")
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	assert.ErrorIs(t, f.er.RecordErased(ctx, "c"), repository.ErrNoTransaction)
	assert.ErrorIs(t, f.er.ActAsSystem(ctx), repository.ErrNoTransaction)
	_, err = f.er.IsErased(ctx, "c")
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	c, _ := erasure.NewConfirmation(testKeys, "service-ordering", "c", erasure.OutcomeErased, t0, nil)
	assert.ErrorIs(t, f.er.QueueConfirmation(ctx, c), repository.ErrNoTransaction)
}

func TestErase_EveryStatementFailureRollsBackAndIsReturned(t *testing.T) {
	for _, tc := range []struct{ name, kind, match string }{
		{"lock", "sql", "pg_advisory_xact_lock"},
		{"order ids", "query", "service_orders"},
		{"scrub headers", "sql", "UPDATE outbox_events SET headers"},
		{"scrub payload", "sql", "SET payload"},
		{"strip place", "sql", "UPDATE service_order_items"},
		{"anonymise", "update", "service_orders"},
		{"redact", "sql", "audit.redact_subject"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEraseFixture(t)
			o := f.order(t, "ext-1", "cust-1", "staff-1")
			var boom error
			if tc.kind == "sql" {
				boom = failSQL(f.db, tc.match)
			} else {
				boom = failOn(f.db, tc.kind, tc.match)
			}
			_, err := f.erase(t, "cust-1")
			assert.ErrorIs(t, err, boom)
			got := f.count(t, `SELECT count(*) FROM service_orders WHERE id = ? AND customer_id = 'cust-1'`, o.ID)
			assert.EqualValues(t, 1, got, "nothing of the failed erase is kept")
		})
	}
}

func TestIsErased_TakesTheLedgerAndFailuresAreReturned(t *testing.T) {
	f := newEraseFixture(t)
	check := func() bool {
		var erased bool
		require.NoError(t, f.runAs(t, "u", func(ctx context.Context) (err error) {
			erased, err = f.er.IsErased(ctx, upperID)
			return err
		}))
		return erased
	}
	assert.False(t, check())
	require.NoError(t, f.runAs(t, "u", func(ctx context.Context) error { return f.er.RecordErased(ctx, lowerID) }))
	assert.True(t, check(), "the ledger holds the canonical form whatever form is asked")

	for _, match := range []string{"pg_advisory_xact_lock", "SELECT EXISTS"} {
		failing := newEraseFixture(t)
		boom := failSQL(failing.db, match)
		err := failing.runAs(t, "u", func(ctx context.Context) error { _, err := failing.er.IsErased(ctx, "c"); return err })
		assert.ErrorIs(t, err, boom, match)
	}
}

func TestRecordErased_IsIdempotent(t *testing.T) {
	f := newEraseFixture(t)
	for i := 0; i < 2; i++ {
		require.NoError(t, f.runAs(t, "u", func(ctx context.Context) error { return f.er.RecordErased(ctx, "c") }))
	}
	assert.EqualValues(t, 1, f.count(t, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys.CustomerRef("c")))
}

func TestQueueConfirmation_StoresTheRowWithoutAUserAndWithTheCorrelationID(t *testing.T) {
	f := newEraseFixture(t)
	c, err := erasure.NewConfirmation(testKeys, "service-ordering", "c", erasure.OutcomeErased, t0, map[string]int64{"service_orders": 1})
	require.NoError(t, err)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyCorrelationID, "corr-9")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, "cust")
	require.NoError(t, repository.NewTransactionManager(f.db).Run(ctx, func(ctx context.Context) error { return f.er.QueueConfirmation(ctx, c) }))
	require.NoError(t, repository.NewTransactionManager(f.db).Run(context.Background(), func(ctx context.Context) error { return f.er.QueueConfirmation(ctx, c) }))

	var rows []repository.OutboxEventModel
	require.NoError(t, f.db.Order("created_at").Find(&rows, "routing_key = ?", erasure.ConfirmationRoutingKey).Error)
	require.Len(t, rows, 2)
	assert.Equal(t, repository.StatusPending, rows[0].Status)
	assert.JSONEq(t, `{"X-Correlation-ID":"corr-9"}`, string(rows[0].Headers))
	assert.JSONEq(t, `{}`, string(rows[1].Headers))
	assert.Contains(t, string(rows[0].Payload), `"service": "service-ordering"`)

	bad := c
	bad.Outcome = "x"
	err = repository.NewTransactionManager(f.db).Run(context.Background(), func(ctx context.Context) error { return f.er.QueueConfirmation(ctx, bad) })
	assert.Error(t, err)
}

// The order of an erased customer is moved on as the system: the user of the message may be the customer.
func TestTheOrderOfAnErasedCustomerIsWrittenAsTheSystem(t *testing.T) {
	f := newEraseFixture(t)
	o := f.order(t, "ext-1", "cust-1", "staff-1")
	_, err := f.erase(t, "cust-1")
	require.NoError(t, err)
	live := f.order(t, "ext-2", "cust-2", "staff-1")
	o.State = domain.StateInProgress
	live.State = domain.StateInProgress

	for _, tc := range []struct {
		name  string
		order domain.Order
		want  string
	}{{"anonymised order", o, "system.service-ordering"}, {"another customer's order", live, "cust-user"}} {
		require.NoError(t, f.runAs(t, "cust-user", func(ctx context.Context) error {
			found, err := f.repo.FindOrder(ctx, domain.OrderRef{ID: tc.order.ID}, true)
			require.NoError(t, err)
			return f.repo.SaveTransition(ctx, func() domain.Order { found.State = domain.StateInProgress; return found }())
		}), tc.name)
		var user string
		require.NoError(t, f.db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'service_orders' AND action = 'U' AND new_data->>'id' = ? ORDER BY action_tstamp_clk DESC LIMIT 1`, tc.order.ID).Scan(&user).Error)
		assert.Equal(t, tc.want, user, tc.name)
	}
	assert.Equal(t, "cust-user", audituser.FromContext(context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "cust-user"), ""))
}

func TestTheInProgressLockAndTheCompensationOfAnErasedCustomerAreTheSystems(t *testing.T) {
	f := newEraseFixture(t)
	o := f.order(t, "ext-1", "cust-1", "staff-1")
	act := domain.PlanActivations(o, t0)
	require.NotEmpty(t, act)
	require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.CreateActivations(ctx, act) }))
	c := domain.NewCompensation(act[0], t0)
	require.NoError(t, f.run(func(ctx context.Context) error { _, err := f.repo.CreateCompensation(ctx, c); return err }))
	require.NoError(t, f.db.Exec(`UPDATE service_orders SET state = 'inProgress', started_at = ? WHERE id = ?`, t0, o.ID).Error)
	_, err := f.erase(t, "cust-1")
	require.NoError(t, err)

	userOf := func(table string) string {
		var u string
		require.NoError(t, f.db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = ? AND action = 'U' ORDER BY action_tstamp_clk DESC LIMIT 1`, table).Scan(&u).Error)
		return u
	}
	require.NoError(t, f.runAs(t, "cust-user", func(ctx context.Context) error {
		found, err := f.repo.LockInProgressSince(ctx, o.ID, t0.Add(time.Hour))
		require.NoError(t, err)
		found.State = domain.StateFailed
		return f.repo.SaveTransition(ctx, found)
	}))
	assert.Equal(t, "system.service-ordering", userOf("service_orders"))
	require.NoError(t, f.runAs(t, "cust-user", func(ctx context.Context) error {
		got, err := f.repo.FindCompensation(ctx, c.ExternalID, true)
		require.NoError(t, err)
		got.Attempts = 2
		return f.repo.SaveCompensation(ctx, got)
	}))
	assert.Equal(t, "system.service-ordering", userOf("activation_compensations"))

	boom := failOn(f.db, "query", "service_orders")
	err = f.run(func(ctx context.Context) error {
		_, err := f.repo.FindCompensation(ctx, c.ExternalID, true)
		return err
	})
	assert.ErrorIs(t, err, boom)
}

func TestActAsSystem_AttributesTheRestOfTheTransaction(t *testing.T) {
	f := newEraseFixture(t)
	require.NoError(t, f.runAs(t, "cust-user", func(ctx context.Context) error {
		if err := f.er.ActAsSystem(ctx); err != nil {
			return err
		}
		_, _, err := f.repo.CreateOrder(ctx, domain.NewOrder(request("ext-1"), t0))
		return err
	}))
	assert.EqualValues(t, 0, f.count(t, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'cust-user' AND table_name = 'service_orders'`))
	assert.EqualValues(t, 1, f.count(t, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'system.service-ordering' AND table_name = 'service_orders'`))
}

// failSystemSwitch makes the statement that attributes a transaction to the system user fail, and
// only that one (the transaction manager sets the acting user of the message first).
func failSystemSwitch(db *gorm.DB) error {
	boom := errors.New("injected failure of the switch to the system user")
	fail := func(tx *gorm.DB) {
		for _, v := range tx.Statement.Vars {
			if v == repository.SystemUser && strings.Contains(tx.Statement.SQL.String(), "set_config") {
				_ = tx.AddError(boom)
			}
		}
	}
	_ = db.Callback().Raw().Before("gorm:raw").Register("failswitch:raw", fail)
	_ = db.Callback().Row().Before("gorm:row").Register("failswitch:row", fail)
	return boom
}

func TestTheSwitchToTheSystemUserFailingFailsTheRead(t *testing.T) {
	f := newEraseFixture(t)
	o := f.order(t, "ext-1", "cust-1", "staff-1")
	_, err := f.erase(t, "cust-1")
	require.NoError(t, err)
	boom := failSystemSwitch(f.db)
	err = f.runAs(t, "u", func(ctx context.Context) error {
		_, err := f.repo.FindOrder(ctx, domain.OrderRef{ID: o.ID}, true)
		return err
	})
	assert.ErrorIs(t, err, boom)
}

func TestActAsSystem_FailureIsReturned(t *testing.T) {
	f := newEraseFixture(t)
	boom := failSystemSwitch(f.db)
	err := f.runAs(t, "u", func(ctx context.Context) error { return f.er.ActAsSystem(ctx) })
	assert.ErrorIs(t, err, boom)
}

func TestTheSwitchToTheSystemUserFailingFailsTheLockAndTheCompensationRead(t *testing.T) {
	f := newEraseFixture(t)
	o := f.order(t, "ext-1", "cust-1", "staff-1")
	act := domain.PlanActivations(o, t0)
	require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.CreateActivations(ctx, act) }))
	c := domain.NewCompensation(act[0], t0)
	require.NoError(t, f.run(func(ctx context.Context) error { _, err := f.repo.CreateCompensation(ctx, c); return err }))
	require.NoError(t, f.db.Exec(`UPDATE service_orders SET state = 'inProgress', started_at = ? WHERE id = ?`, t0, o.ID).Error)
	_, err := f.erase(t, "cust-1")
	require.NoError(t, err)
	boom := failSystemSwitch(f.db)

	err = f.runAs(t, "u", func(ctx context.Context) error {
		_, err := f.repo.LockInProgressSince(ctx, o.ID, t0.Add(time.Hour))
		return err
	})
	assert.ErrorIs(t, err, boom)
	err = f.runAs(t, "u", func(ctx context.Context) error {
		_, err := f.repo.FindCompensation(ctx, c.ExternalID, true)
		return err
	})
	assert.ErrorIs(t, err, boom)
}
