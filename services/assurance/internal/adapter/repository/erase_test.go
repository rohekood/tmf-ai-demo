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
	"tmf/services/assurance/internal/adapter/repository"
	"tmf/services/assurance/internal/core/domain"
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

// ticketFor stores a manual ticket of the customer with free text that names a person, and moves it to
// resolved so the audit trigger has update rows too.
func ticketFor(t *testing.T, db *gorm.DB, customer, name string) domain.Ticket {
	t.Helper()
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)
	req := manual(name)
	req.Description, req.CustomerID, req.OrderID = "Jane Doe, 12 Main Street, asked to call back", customer, "po-7"
	tk, _ := create(t, repo, db, tm, domain.NewTicket(req, t0))
	_, terr := tk.Transition(domain.StatusResolved, domain.TransitionRequest{Resolution: "called Jane Doe", Reason: "Jane asked"}, t0.Add(time.Hour))
	require.NoError(t, terr)
	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error { return repo.SaveTransition(ctx, tk) }))
	return tk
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

// The tickets of the customer lose their free text and their customer link and stay as operational
// records; another customer's tickets are untouched; the audit copies and the outbox rows that name
// the customer or one of its tickets are redacted and scrubbed.
func TestAnonymise_ClearsTheFreeTextAndTheLinkAndRedactsAuditAndOutbox(t *testing.T) {
	db := newDB(t)
	a := ticketFor(t, db, "cust-1", "Call Jane Doe")
	b := ticketFor(t, db, "cust-1", "Second ticket")
	c := ticketFor(t, db, "cust-2", "Other customer")
	// The event of a ticket names the customer; an event of the second ticket written without the
	// customer id is found by the ticket id.
	mine := seedOutbox(t, db, "evt.troubleticket.created", "PENDING", `{"troubleTicket":{"id":"`+a.ID+`","customerId":"cust-1","name":"Call Jane Doe"}}`, "1 minute")
	byTicket := seedOutbox(t, db, "evt.troubleticket.resolved", "FAILED", `{"troubleTicket":{"id":"`+b.ID+`","resolution":"called Jane Doe"}}`, "1 minute")
	published := seedOutbox(t, db, "evt.troubleticket.created", "PUBLISHED", `{"troubleTicket":{"id":"x","customerId":"cust-1"}}`, "1 hour")
	old := seedOutbox(t, db, "evt.troubleticket.created", "PUBLISHED", `{"troubleTicket":{"id":"y","customerId":"cust-1"}}`, "30 days")
	other := seedOutbox(t, db, "evt.troubleticket.created", "PENDING", `{"troubleTicket":{"id":"`+c.ID+`","customerId":"cust-2"}}`, "1 minute")
	unrelated := seedOutbox(t, db, "evt.order.sla.breached", "PENDING", `{"orderSla":{"customerId":"cust-2"}}`, "1 minute")

	res, err := anonymise(t, db, "cust-1")

	require.NoError(t, err)
	assert.EqualValues(t, 2, res.Tickets)
	assert.EqualValues(t, 3, res.OutboxRows, "the pending, failed and young published rows; the old published row is the pruner's")
	assert.Positive(t, res.AuditRows)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM trouble_tickets WHERE customer_id = 'cust-1'`))
	assert.EqualValues(t, 2, count(t, db, `SELECT count(*) FROM trouble_tickets WHERE id IN (?, ?) AND customer_id LIKE 'erased-%'
		AND name = '' AND description = '' AND resolution = '' AND status_change_reason = '' AND status = 'resolved' AND order_id <> ''`, a.ID, b.ID),
		"the tickets stay, with their state and order, as operational records")
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM trouble_tickets WHERE id = ? AND customer_id = 'cust-2' AND name = 'Other customer'`, c.ID))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(DISTINCT customer_id) FROM trouble_tickets WHERE id IN (?, ?)`, a.ID, b.ID), "one tombstone id per erase")

	for _, key := range []string{"cust-1", "Jane", "Main Street", "Call Jane Doe", "Second ticket"} {
		like := "%" + key + "%"
		assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions
			WHERE table_name = 'trouble_tickets' AND COALESCE(new_data, original_data) ->> 'id' IN (?, ?)
			  AND (original_data::text LIKE ? OR new_data::text LIKE ? OR query LIKE ?)`, a.ID, b.ID, like, like, like), "audit rows still name %s", key)
	}
	assert.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'trouble_tickets'
		AND COALESCE(new_data, original_data) ->> 'customer_id' = 'cust-2' AND COALESCE(original_data, new_data) ->> 'redacted' IS NULL`), "another customer's audit rows stay")
	assert.NotZero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE original_data ->> 'redacted' = 'true'`))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'trouble_tickets'
		AND original_data ->> 'id' = ? AND original_data ->> 'status' = 'acknowledged' AND original_data ->> 'redacted' = 'true'`, a.ID),
		"a redacted row keeps the ticket id and state")

	for _, id := range []string{mine, byTicket} {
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
	for _, id := range []string{other, unrelated} {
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

func TestAnonymise_UnknownCustomerFindsNothing(t *testing.T) {
	db := newDB(t)
	ticketFor(t, db, "cust-1", "a ticket")

	res, err := anonymise(t, db, "nobody")
	require.NoError(t, err)
	assert.Equal(t, domain.ErasureResult{}, res)
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM trouble_tickets WHERE customer_id = 'cust-1' AND name = 'a ticket'`))
}

func TestAnonymise_FailuresRollBackAndAreReturned(t *testing.T) {
	for _, substr := range []string{
		"FOR UPDATE", "UPDATE outbox_events SET headers", `SET payload`, "UPDATE trouble_tickets SET name", "audit.redact_subject",
	} {
		t.Run(substr, func(t *testing.T) {
			db := newDB(t)
			tk := ticketFor(t, db, "cust-1", "a ticket")
			seedOutbox(t, db, "evt.troubleticket.created", "PENDING", `{"troubleTicket":{"id":"`+tk.ID+`","customerId":"cust-1"}}`, "1 minute")
			off := failSQL(t, db, substr)

			_, err := anonymise(t, db, "cust-1")

			require.ErrorIs(t, err, errInjected)
			off()
			assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM trouble_tickets WHERE customer_id = 'cust-1' AND name = 'a ticket'`), "rolled back")
			assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM outbox_events WHERE status = 'PENDING'`), "rolled back")
		})
	}
}

// A status change that is running holds its ticket's row and writes its outbox event before it
// commits: the erase waits for it, so its scrub sees that event (a scrub that ran first would miss
// it, and the relay would publish the customer's free text after the erase).
func TestAnonymise_WaitsForARunningStatusChangeAndScrubsItsEvent(t *testing.T) {
	db := newDB(t)
	repo, tm := repository.NewRepo(db), repository.NewTransactionManager(db)
	req := manual("Call Jane Doe")
	req.CustomerID = "cust-1"
	tk, _ := create(t, repo, db, tm, domain.NewTicket(req, t0))

	holding, release, erased := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	changed := make(chan error, 1)
	go func() {
		changed <- tm.Run(context.Background(), func(ctx context.Context) error {
			if _, err := repo.FindTicket(ctx, tk.ID, true); err != nil {
				return err
			}
			tx, err := repository.WriteTx(ctx)
			if err != nil {
				return err
			}
			err = tx.Create(&repository.OutboxEventModel{RoutingKey: "evt.troubleticket.resolved", Status: repository.StatusPending,
				Payload: []byte(`{"troubleTicket":{"id":"` + tk.ID + `","resolution":"called Jane Doe"}}`)}).Error
			close(holding)
			<-release
			return err
		})
	}()
	<-holding
	go func() {
		_, err := anonymise(t, db, "cust-1")
		erased <- err
	}()
	select {
	case err := <-erased:
		t.Fatalf("the erase did not wait for the running status change: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	require.NoError(t, <-changed)
	require.NoError(t, <-erased)

	var payload string
	require.NoError(t, db.Raw(`SELECT payload::text FROM outbox_events WHERE routing_key = 'evt.troubleticket.resolved'`).Scan(&payload).Error)
	assert.JSONEq(t, `{"redacted": true}`, payload)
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

// The confirmation row carries the correlation id and no user, and its payload never the id.
func TestErasureRepo_QueueConfirmation(t *testing.T) {
	db := newDB(t)
	repo := newErasureRepo(t, db)
	c, err := erasure.NewConfirmation(testKeys(t), "assurance", "cust-1", erasure.OutcomeErased, time.Now(), map[string]int64{"trouble_tickets": 1})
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
	ledger := read("000008_erased_customers.up.sql")
	require.Contains(t, ledger, lock, "MIGRATIONS.md s.3: DDL sets a lock_timeout")
	assert.True(t, strings.HasSuffix(ledger, lock+up), "the kit's ledger migration, unedited")
	lossy := read("000008_erased_customers.down.sql")
	assert.True(t, strings.HasPrefix(lossy, "-- LOSSY:"), "a down file that drops data says so (MIGRATIONS.md s.4)")
	assert.True(t, strings.HasSuffix(lossy, lock+down))

	auditUp, auditDown, err := erasure.AuditRedactMigration(auditRedactConfig())
	require.NoError(t, err)
	audit := read("000009_audit_redact_subject.up.sql")
	require.Contains(t, audit, lock)
	assert.True(t, strings.HasSuffix(audit, lock+auditUp), "the kit's audit migration, unedited")
	assert.True(t, strings.HasSuffix(read("000009_audit_redact_subject.down.sql"), lock+auditDown))
	assert.Contains(t, auditUp, "PseudonymiseActor is on", "an operator's own ticket writes carry their name; a customer's own requests their id")
}

// auditRedactConfig is what this service decides about the audit redaction: a redacted ticket keeps
// ids, state and dates, and loses the customer and the free text.
func auditRedactConfig() erasure.AuditRedactConfig {
	return erasure.AuditRedactConfig{
		AppRole: "CURRENT_USER", PseudonymiseActor: true,
		Tables: []erasure.AuditTable{
			{Name: "trouble_tickets", Keep: []string{"id", "severity", "ticket_type", "source", "source_key", "status", "order_id", "service_order_id", "saga_id",
				"resolution_code", "created_at", "updated_at", "resolved_at", "expected_resolution_date", "sla_breached_at"}},
		},
	}
}

// The whitelist keeps every column of trouble_tickets except the personal ones: a column added
// later must be decided here, not leak into a redacted audit row by default.
func TestAuditWhitelistCoversTheNonPersonalColumns(t *testing.T) {
	db := newDB(t)
	up, err := os.ReadFile(filepath.Join("migrations", "000009_audit_redact_subject.up.sql"))
	require.NoError(t, err)
	start := strings.Index(string(up), "$cfg$") + len("$cfg$")
	end := strings.Index(string(up)[start:], "$cfg$") + start
	var cfg map[string]struct {
		Keep []string `json:"keep"`
	}
	require.NoError(t, json.Unmarshal(up[start:end], &cfg))
	personal := map[string]bool{"customer_id": true, "name": true, "description": true, "resolution": true, "status_change_reason": true}
	var cols []string
	require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = 'trouble_tickets' AND table_schema = 'public' ORDER BY ordinal_position`).Scan(&cols).Error)
	kept := map[string]bool{}
	for _, k := range cfg["trouble_tickets"].Keep {
		kept[k] = true
	}
	for _, c := range cols {
		if personal[c] {
			assert.False(t, kept[c], "%s is personal and must not be kept", c)
		} else {
			assert.True(t, kept[c], "%s is not personal: keep it, or list it as personal here", c)
		}
	}
	assert.Len(t, cfg["trouble_tickets"].Keep, len(cols)-len(personal), "the whitelist names no column the table lacks")
}
