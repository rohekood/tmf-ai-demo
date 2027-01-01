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
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/appointment/internal/adapter/repository"
	"tmf/services/appointment/internal/core/domain"
)

const retention = 7 * 24 * time.Hour

var (
	keysOnce sync.Once
	keys     *erasure.Keys
)

// testKeys are the public development keys (APP_ENV=test), loaded once: the loader warns each time.
func testKeys(t *testing.T) *erasure.Keys {
	t.Helper()
	keysOnce.Do(func() {
		var err error
		keys, err = erasure.LoadConsumerKeys(func(k string) string {
			if k == erasure.EnvAppEnv {
				return "test"
			}
			return ""
		})
		require.NoError(t, err)
	})
	return keys
}

var errInjected = errors.New("injected failure")

// failSQL makes every statement that contains substr fail, until the returned function turns it
// off. A callback cannot be removed, so it reads the switch.
func failSQL(t *testing.T, db *gorm.DB, substr string) (off func()) {
	t.Helper()
	var active atomic.Bool
	active.Store(true)
	hook := func(tx *gorm.DB) {
		if active.Load() && strings.Contains(tx.Statement.SQL.String(), substr) {
			_ = tx.AddError(errInjected)
		}
	}
	name := "failsql:" + substr
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register(name, hook))
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register(name, hook))
	return func() { active.Store(false) }
}

// failRead makes every model query of the table fail (a query's SQL is built after the callbacks
// before it run, so it is matched by table), until the returned function turns it off.
func failRead(t *testing.T, db *gorm.DB, table string) (off func()) {
	t.Helper()
	var active atomic.Bool
	active.Store(true)
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("failread:"+table, func(tx *gorm.DB) {
		if active.Load() && tx.Statement.Table == table {
			_ = tx.AddError(errInjected)
		}
	}))
	return func() { active.Store(false) }
}

func count(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
	return n
}

func newErasureRepo(t *testing.T, db *gorm.DB) *repository.ErasureRepo {
	t.Helper()
	return repository.NewErasureRepo(db, testKeys(t), retention)
}

// bookFor books an appointment of the customer for the order in the slot of the technician.
func bookFor(t *testing.T, db *gorm.DB, id, tech, customer, order string, start time.Time) {
	t.Helper()
	a, w := booking(uid(id), tech, start)
	a.CustomerID, a.OrderID, w.OrderID = customer, order, order
	a.Place = domain.Place{City: "Tallinn", Postcode: "10111"}
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repository.NewRepo(db).CreateAppointment(ctx, a, w) }))
}

// anonymise runs Anonymise in a transaction, as the use case does.
func anonymise(t *testing.T, db *gorm.DB, customer string) (domain.ErasureResult, error) {
	t.Helper()
	var res domain.ErasureResult
	err := run(t, db, func(ctx context.Context) error {
		var err error
		res, err = newErasureRepo(t, db).Anonymise(ctx, customer, erasure.NewTombstoneID())
		return err
	})
	return res, err
}

func seedOutbox(t *testing.T, db *gorm.DB, key, status, payload, age string) string {
	t.Helper()
	var id string
	require.NoError(t, db.Raw(`INSERT INTO outbox_events (id, routing_key, payload, headers, status, created_at)
		VALUES (gen_random_uuid(), ?, ?::jsonb, '{"X-User-ID":"jane"}'::jsonb, ?, now() - ?::interval) RETURNING id`,
		key, payload, status, age).Scan(&id).Error)
	return id
}

func outboxRow(t *testing.T, db *gorm.DB, id string) (status, payload string, headers *string) {
	t.Helper()
	var row struct {
		Status, Payload string
		Headers         *string
	}
	require.NoError(t, db.Raw(`SELECT status, payload::text AS payload, headers::text AS headers FROM outbox_events WHERE id = ?`, id).Scan(&row).Error)
	return row.Status, row.Payload, row.Headers
}

// The appointments and work orders of the customer lose the customer, the order and the place, and
// stay as anonymous bookings; another customer's rows are untouched; the audit copies and the
// outbox rows that name the customer are redacted and scrubbed.
func TestAnonymise_RemovesTheCustomerFromAppointmentsWorkOrdersAuditAndOutbox(t *testing.T) {
	db := newDB(t)
	bookFor(t, db, "01", "TECH-001", "cust-1", "po-1", slot)
	bookFor(t, db, "02", "TECH-001", "cust-1", "po-2", slot.Add(2*time.Hour))
	bookFor(t, db, "03", "TECH-002", "cust-2", "po-3", slot)
	// The events of the first visit: the customer is in the appointment event, the work order event
	// carries the appointment id only.
	mine := seedOutbox(t, db, "evt.appointment.booked", "PENDING", `{"appointment":{"id":"`+uid("01")+`","customerId":"cust-1","productOrderId":"po-1"}}`, "1 minute")
	mineWO := seedOutbox(t, db, "evt.workorder.created", "FAILED", `{"workOrder":{"id":"w","appointmentId":"`+uid("02")+`","productOrderId":"po-2"}}`, "1 minute")
	published := seedOutbox(t, db, "evt.appointment.booked", "PUBLISHED", `{"appointment":{"id":"x","customerId":"cust-1"}}`, "1 hour")
	old := seedOutbox(t, db, "evt.appointment.booked", "PUBLISHED", `{"appointment":{"id":"y","customerId":"cust-1"}}`, "30 days")
	other := seedOutbox(t, db, "evt.appointment.booked", "PENDING", `{"appointment":{"id":"`+uid("03")+`","customerId":"cust-2"}}`, "1 minute")
	otherWO := seedOutbox(t, db, "evt.workorder.created", "PENDING", `{"workOrder":{"id":"w3","appointmentId":"`+uid("03")+`"}}`, "1 minute")

	res, err := anonymise(t, db, "cust-1")

	require.NoError(t, err)
	assert.EqualValues(t, 2, res.Appointments)
	assert.EqualValues(t, 2, res.WorkOrders)
	assert.EqualValues(t, 3, res.OutboxRows, "the pending, failed and young published rows; the old published row is the pruner's")
	assert.Positive(t, res.AuditRows)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM appointments WHERE customer_id = 'cust-1' OR order_id IN ('po-1','po-2') OR place_id <> '' AND id IN (?, ?) OR place_city <> '' AND id IN (?, ?)`, uid("01"), uid("02"), uid("01"), uid("02")))
	assert.EqualValues(t, 2, count(t, db, `SELECT count(*) FROM appointments WHERE id IN (?, ?) AND customer_id = '' AND order_id = '' AND place_id = '' AND place_city = '' AND place_postcode = '' AND status = 'confirmed'`, uid("01"), uid("02")), "the slots stay as anonymous bookings")
	assert.EqualValues(t, 2, count(t, db, `SELECT count(*) FROM work_orders WHERE appointment_id IN (?, ?) AND order_id = ''`, uid("01"), uid("02")))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM appointments WHERE customer_id = 'cust-2' AND order_id = 'po-3' AND place_city = 'Tallinn'`))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM work_orders WHERE order_id = 'po-3'`))

	// The audit rows of the customer's two appointments and their work orders (another customer's
	// are in the same city).
	for _, key := range []string{"cust-1", "po-1", "po-2", "Tallinn", "10111", "place-1"} {
		like := "%" + key + "%"
		assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions
			WHERE ((table_name = 'appointments' AND COALESCE(new_data, original_data) ->> 'id' IN (?, ?))
			    OR (table_name = 'work_orders' AND COALESCE(new_data, original_data) ->> 'appointment_id' IN (?, ?)))
			  AND (original_data::text LIKE ? OR new_data::text LIKE ? OR query LIKE ?)`, uid("01"), uid("02"), uid("01"), uid("02"), like, like, like), "audit rows still name %s", key)
	}
	assert.NotZero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE original_data ->> 'redacted' = 'true'`))
	assert.EqualValues(t, 0, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE original_data->>'customer_id' = 'cust-2' AND original_data ->> 'redacted' = 'true'`), "another customer's audit rows stay")

	for _, id := range []string{mine, mineWO} {
		status, payload, headers := outboxRow(t, db, id)
		assert.Equal(t, "DEAD", status, "a scrubbed row is never relayed")
		assert.JSONEq(t, `{"redacted": true}`, payload)
		assert.Nil(t, headers)
	}
	status, payload, headers := outboxRow(t, db, published)
	assert.Equal(t, "PUBLISHED", status)
	assert.JSONEq(t, `{"redacted": true}`, payload)
	assert.Nil(t, headers)
	_, payload, _ = outboxRow(t, db, old)
	assert.Contains(t, payload, "cust-1", "older than the pruner's retention: the pruner deletes it")
	for _, id := range []string{other, otherWO} {
		status, payload, headers := outboxRow(t, db, id)
		assert.Equal(t, "PENDING", status)
		assert.NotContains(t, payload, "redacted")
		assert.NotNil(t, headers)
	}

	// A second run finds nothing to change.
	again, err := anonymise(t, db, "cust-1")
	require.NoError(t, err)
	assert.Equal(t, domain.ErasureResult{}, again)
}

// The anonymised cancel events of a visit the erase cancelled name nobody: the scrub leaves them
// (PENDING, payload and headers intact) while the customer's ordinary rows of the same appointment
// are scrubbed. Mutation check: dropping the anonymised exclusion from outboxMatch redacts both.
func TestAnonymise_LeavesTheAnonymisedCancelEvents(t *testing.T) {
	db := newDB(t)
	bookFor(t, db, "01", "TECH-001", "cust-1", "po-1", slot)
	apptBody := `{"appointment":{"id":"` + uid("01") + `","status":"cancelled"},"anonymised":true}`
	woBody := `{"workOrder":{"id":"w","appointmentId":"` + uid("01") + `","state":"cancelled"},"anonymised":true}`
	apptCancel := seedOutbox(t, db, "evt.appointment.cancelled", "PENDING", apptBody, "1 minute")
	woCancel := seedOutbox(t, db, "evt.workorder.cancelled", "PENDING", woBody, "1 minute")
	booked := seedOutbox(t, db, "evt.appointment.booked", "PENDING", `{"appointment":{"id":"`+uid("01")+`","customerId":"cust-1"}}`, "2 minutes")
	falseFlag := seedOutbox(t, db, "evt.appointment.cancelled", "PENDING", `{"appointment":{"id":"`+uid("01")+`","customerId":"cust-1"},"anonymised":false}`, "1 minute")

	res, err := anonymise(t, db, "cust-1")

	require.NoError(t, err)
	assert.EqualValues(t, 2, res.OutboxRows)
	for id, body := range map[string]string{apptCancel: apptBody, woCancel: woBody} {
		status, payload, headers := outboxRow(t, db, id)
		assert.Equal(t, "PENDING", status)
		assert.JSONEq(t, body, payload)
		assert.NotNil(t, headers)
	}
	for _, id := range []string{booked, falseFlag} {
		status, payload, _ := outboxRow(t, db, id)
		assert.Equal(t, "DEAD", status)
		assert.JSONEq(t, `{"redacted": true}`, payload)
	}
}

// The audit copy of a work order carries the order id, not the customer id: found by the order ids
// the customer's appointments held.
func TestAnonymise_RedactsTheOrderIdOfWorkOrderAuditRows(t *testing.T) {
	db := newDB(t)
	bookFor(t, db, "01", "TECH-001", "cust-1", "po-1", slot)
	require.NotZero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'work_orders' AND new_data ->> 'order_id' = 'po-1'`))

	_, err := anonymise(t, db, "cust-1")

	require.NoError(t, err)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'work_orders' AND (new_data::text LIKE '%po-1%' OR original_data::text LIKE '%po-1%')`))
	assert.NotZero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'work_orders' AND new_data ->> 'redacted' = 'true' AND new_data ->> 'order_id' LIKE 'erased-%'`))
}

// An appointment booked without an order and a customer that holds nothing: nothing to do, nothing
// found, and no audit row of an order is looked up.
func TestAnonymise_UnknownCustomerFindsNothing(t *testing.T) {
	db := newDB(t)
	bookFor(t, db, "01", "TECH-001", "cust-1", "", slot)

	res, err := anonymise(t, db, "nobody")
	require.NoError(t, err)
	assert.Equal(t, domain.ErasureResult{}, res)

	res, err = anonymise(t, db, "cust-1")
	require.NoError(t, err)
	assert.EqualValues(t, 1, res.Appointments)
	assert.Zero(t, res.WorkOrders, "its work order named no order")
}

func TestAnonymise_FailuresRollBackAndAreReturned(t *testing.T) {
	for _, substr := range []string{
		"table:appointments", "UPDATE outbox_events SET headers", `SET payload`, "UPDATE work_orders", "UPDATE appointments SET customer_id", "audit.redact_subject",
	} {
		t.Run(substr, func(t *testing.T) {
			db := newDB(t)
			bookFor(t, db, "01", "TECH-001", "cust-1", "po-1", slot)
			seedOutbox(t, db, "evt.appointment.booked", "PENDING", `{"appointment":{"id":"`+uid("01")+`","customerId":"cust-1"}}`, "1 minute")
			var off func()
			if table, ok := strings.CutPrefix(substr, "table:"); ok {
				off = failRead(t, db, table)
			} else {
				off = failSQL(t, db, substr)
			}

			_, err := anonymise(t, db, "cust-1")

			require.ErrorIs(t, err, errInjected)
			off()
			assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM appointments WHERE customer_id = 'cust-1'`), "rolled back")
		})
	}
}

// The order ids are looked up with a failing statement of their own: the redaction by order id.
func TestAnonymise_FailureOfTheRedactionByOrderId(t *testing.T) {
	db := newDB(t)
	bookFor(t, db, "01", "TECH-001", "cust-1", "po-1", slot)
	var calls atomic.Int32
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("fail:second-redaction", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "audit.redact_subject") && calls.Add(1) == 2 {
			_ = tx.AddError(errInjected)
		}
	}))

	_, err := anonymise(t, db, "cust-1")

	require.ErrorIs(t, err, errInjected)
}

// Every method that writes needs the transaction of TransactionManager.Run.
func TestErasureRepo_WritesNeedATransaction(t *testing.T) {
	db := newDB(t)
	repo := newErasureRepo(t, db)
	ctx := context.Background()

	assert.ErrorIs(t, repo.LockCustomer(ctx, "c"), repository.ErrNoTransaction)
	_, err := repo.IsErased(ctx, "c")
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	_, err = repo.Anonymise(ctx, "c", "erased-x")
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.RecordErased(ctx, "c"), repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.QueueConfirmation(ctx, erasure.Confirmation{}), repository.ErrNoTransaction)
}

// The ledger: recording is idempotent, the check finds the customer in any form of its id, and
// holds the lock; a failed statement is returned.
func TestErasureRepo_LedgerRoundTrip(t *testing.T) {
	db := newDB(t)
	repo := newErasureRepo(t, db)
	const upper, lower = "0A1B2C3D-0000-4000-8000-ABCDEF012345", "0a1b2c3d-0000-4000-8000-abcdef012345"

	erased := func(id string) (got bool) {
		require.NoError(t, run(t, db, func(ctx context.Context) error {
			var err error
			got, err = repo.IsErased(ctx, id)
			return err
		}))
		return got
	}
	assert.False(t, erased(lower))
	for range 2 {
		require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.RecordErased(ctx, lower) }))
	}
	assert.True(t, erased(lower))
	assert.True(t, erased(" "+upper+" "), "the ledger is checked by the canonical id")
	assert.False(t, erased("someone-else"))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM erased_customers`))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref LIKE ?`, "%"+lower+"%"), "the ledger holds the HMAC, never the id")

	for _, substr := range []string{"pg_advisory_xact_lock", "SELECT EXISTS"} {
		off := failSQL(t, db, substr)
		err := run(t, db, func(ctx context.Context) error { _, err := repo.IsErased(ctx, lower); return err })
		require.ErrorIs(t, err, errInjected, substr)
		off()
	}
}

func TestErasureRepo_LiveAppointmentIDs(t *testing.T) {
	db := newDB(t)
	repo := newErasureRepo(t, db)
	bookFor(t, db, "01", "TECH-001", "cust-1", "po-1", slot.Add(2*time.Hour))
	bookFor(t, db, "02", "TECH-001", "cust-1", "po-2", slot)
	bookFor(t, db, "03", "TECH-002", "cust-1", "po-3", slot)
	bookFor(t, db, "04", "TECH-002", "cust-2", "po-4", slot.Add(2*time.Hour))
	require.NoError(t, db.Exec(`UPDATE appointments SET status = 'cancelled' WHERE id = ?`, uid("03")).Error)

	var ids []string
	require.NoError(t, run(t, db, func(ctx context.Context) (err error) {
		ids, err = repo.LiveAppointmentIDs(ctx, "cust-1")
		return err
	}))
	assert.Equal(t, []string{uid("02"), uid("01")}, ids, "confirmed only, by slot")

	defer failRead(t, db, "appointments")()
	_, err := repo.LiveAppointmentIDs(context.Background(), "cust-1")
	assert.ErrorIs(t, err, errInjected)
}

// The confirmation row carries the correlation id and no user, and its payload never the id.
func TestErasureRepo_QueueConfirmation(t *testing.T) {
	db := newDB(t)
	repo := newErasureRepo(t, db)
	c, err := erasure.NewConfirmation(testKeys(t), "appointment", "cust-1", erasure.OutcomeErased, time.Now(), map[string]int64{"appointments": 1})
	require.NoError(t, err)

	ctx := context.WithValue(context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "jane"), rabbitmq.ContextKeyCorrelationID, "corr-1")
	require.NoError(t, repository.NewTransactionManager(db).Run(ctx, func(ctx context.Context) error { return repo.QueueConfirmation(ctx, c) }))
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.QueueConfirmation(ctx, c) }))

	var rows []struct{ RoutingKey, Status, Payload, Headers string }
	require.NoError(t, db.Raw(`SELECT routing_key, status, payload::text AS payload, headers::text AS headers FROM outbox_events ORDER BY created_at`).Scan(&rows).Error)
	require.Len(t, rows, 2)
	for _, r := range rows {
		assert.Equal(t, "evt.privacy.customer.erased", r.RoutingKey)
		assert.Equal(t, "PENDING", r.Status)
		assert.NotContains(t, r.Payload, "cust-1")
		assert.NotContains(t, r.Headers, "jane")
	}
	assert.JSONEq(t, `{"X-Correlation-ID":"corr-1"}`, rows[0].Headers)
	assert.JSONEq(t, `{}`, rows[1].Headers)

	err = run(t, db, func(ctx context.Context) error { return repo.QueueConfirmation(ctx, erasure.Confirmation{}) })
	assert.Error(t, err, "an invalid confirmation is refused")
}

// The committed migrations are the kit's rendering of its templates, so every service has the same
// SQL; a hand edit or a changed template shows here.
func TestMigrationsAreTheKitsTemplates(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("migrations", name))
		require.NoError(t, err)
		return string(b)
	}
	const lock = "SET LOCAL lock_timeout = '5s';\n\n"
	up, down := erasure.LedgerMigration()
	ledger := read("000007_erased_customers.up.sql")
	require.Contains(t, ledger, lock, "MIGRATIONS.md s.3: DDL sets a lock_timeout")
	assert.True(t, strings.HasSuffix(ledger, "\n"+up) || strings.HasSuffix(ledger, lock+up), "the kit's ledger migration, unedited")
	lossy := read("000007_erased_customers.down.sql")
	assert.True(t, strings.HasPrefix(lossy, "-- LOSSY:"), "a down file that drops data says so (MIGRATIONS.md s.4)")
	assert.Equal(t, down, lossy[strings.Index(lossy, "\n")+1:])

	auditUp, auditDown, err := erasure.AuditRedactMigration(auditRedactConfig())
	require.NoError(t, err)
	audit := read("000008_audit_redact_subject.up.sql")
	require.Contains(t, audit, lock)
	assert.True(t, strings.HasSuffix(audit, lock+auditUp), "the kit's audit migration, unedited")
	assert.Equal(t, auditDown, read("000008_audit_redact_subject.down.sql"))
	assert.Contains(t, auditUp, "PseudonymiseActor is on", "a customer's own booking carries the customer id as the actor")
	assert.Contains(t, read("000009_canonical_customer_id.up.sql"), lock)
}

// auditRedactConfig is what this service decides about the audit redaction: what a redacted row keeps.
// An appointment loses the customer, the order and the place; a work order its order, which is also
// the key its audit rows are found by.
func auditRedactConfig() erasure.AuditRedactConfig {
	return erasure.AuditRedactConfig{
		AppRole: "CURRENT_USER", PseudonymiseActor: true,
		Tables: []erasure.AuditTable{
			{Name: "appointments", Keep: []string{"id", "technician_id", "slot_start", "slot_end", "status", "created_at", "updated_at"}},
			{Name: "work_orders", IDKeys: []string{"order_id"}, Keep: []string{"id", "appointment_id", "technician_id", "work_type", "state",
				"scheduled_start", "scheduled_end", "completed_at", "created_at", "updated_at"}},
		},
	}
}

// The whitelists keep every column of appointments and work orders except the personal ones: a
// column added later must be decided here, not leak into a redacted audit row by default.
func TestAuditWhitelistCoversTheNonPersonalColumns(t *testing.T) {
	db := newDB(t)
	up, err := os.ReadFile(filepath.Join("migrations", "000008_audit_redact_subject.up.sql"))
	require.NoError(t, err)
	start := strings.Index(string(up), "$cfg$") + len("$cfg$")
	end := strings.Index(string(up)[start:], "$cfg$") + start
	var cfg map[string]struct {
		Keep []string `json:"keep"`
	}
	require.NoError(t, json.Unmarshal(up[start:end], &cfg))
	dropped := map[string]map[string]bool{
		"appointments": {"customer_id": true, "order_id": true, "place_id": true, "place_city": true, "place_postcode": true},
		"work_orders":  {"order_id": true},
	}
	for table, personal := range dropped {
		var cols []string
		require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = ? AND table_schema = 'public' ORDER BY ordinal_position`, table).Scan(&cols).Error)
		kept := map[string]bool{}
		for _, k := range cfg[table].Keep {
			kept[k] = true
		}
		for _, c := range cols {
			assert.Equal(t, !personal[c], kept[c], "%s.%s: kept in a redacted audit row must be decided", table, c)
		}
	}
}

// The cancelled count is read from the database: it counts the anonymised cancel events of the
// customer's visits, whichever delivery wrote them, and not another customer's, not the ordinary
// cancel events (a user's own cancel) and not an event without the flag.
func TestAnonymise_CountsTheVisitsTheEraseCancelled(t *testing.T) {
	db := newDB(t)
	bookFor(t, db, "01", "TECH-001", "cust-1", "po-1", slot)
	bookFor(t, db, "02", "TECH-001", "cust-1", "po-2", slot.Add(3*time.Hour))
	bookFor(t, db, "03", "TECH-001", "cust-1", "po-3", slot.Add(6*time.Hour))
	bookFor(t, db, "04", "TECH-001", "cust-2", "po-4", slot.Add(9*time.Hour))
	body := func(n string, flag string) string {
		return `{"appointment":{"id":"` + uid(n) + `","status":"cancelled"},"anonymised":` + flag + `}`
	}
	seedOutbox(t, db, "evt.appointment.cancelled", "PUBLISHED", body("01", "true"), "1 hour")
	seedOutbox(t, db, "evt.appointment.cancelled", "PENDING", body("02", "true"), "1 minute")
	seedOutbox(t, db, "evt.workorder.cancelled", "PENDING", `{"workOrder":{"appointmentId":"`+uid("01")+`"},"anonymised":true}`, "1 minute")
	seedOutbox(t, db, "evt.appointment.cancelled", "PENDING", body("03", "false"), "1 minute")
	seedOutbox(t, db, "evt.appointment.cancelled", "PENDING", body("04", "true"), "1 minute")

	res, err := anonymise(t, db, "cust-1")

	require.NoError(t, err)
	assert.EqualValues(t, 2, res.Cancelled)
	assert.EqualValues(t, 3, res.Appointments)
}

func TestAnonymise_TheCancelledCountFailureIsReturned(t *testing.T) {
	db := newDB(t)
	off := failSQL(t, db, "anonymised' = 'true'")
	defer off()

	_, err := anonymise(t, db, "cust-1")

	assert.ErrorIs(t, err, errInjected)
}
