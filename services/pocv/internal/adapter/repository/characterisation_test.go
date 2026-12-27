package repository

import (
	"context"
	"encoding/json"
	"sort"
	"testing"
	"time"

	"tmf/services/pocv/internal/core/domain"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Characterisation tests (GAP-018): they pin what the POCV repository persists and reads back
// against the migrated PostgreSQL schema, independent of how the domain types and the DAOs are
// declared. They were written before the gorm tags left the domain package and must pass
// unchanged on both sides of that refactor.

func charDB(t *testing.T) (*gorm.DB, *SagaRepository, *GormTransactionManager) {
	t.Helper()
	db := setupIntegrationDB(t)
	if db == nil {
		t.SkipNow()
	}
	return db, NewSagaRepository(db), NewTransactionManager(db)
}

func jsonEqual(t *testing.T, what string, got, want []byte) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("%s: stored value %q is not JSON: %v", what, got, err)
	}
	if err := json.Unmarshal(want, &w); err != nil {
		t.Fatal(err)
	}
	gb, _ := json.Marshal(g)
	wb, _ := json.Marshal(w)
	if string(gb) != string(wb) {
		t.Errorf("%s = %s, want %s", what, gb, wb)
	}
}

func TestCharacterisation_SagaFullRoundTrip(t *testing.T) {
	db, repo, tm := charDB(t)
	ctx := asUser("alice")
	customerID, orderID := uuid.NewString(), uuid.NewString()
	created := time.Date(2026, 3, 4, 5, 6, 7, 123456000, time.UTC)
	updated := created.Add(time.Hour)
	saga := &domain.SagaInstance{
		ID: uuid.NewString(), CartID: uuid.NewString(), CustomerID: &customerID, OrderID: &orderID,
		UserID: "auth0|full", CurrentStep: domain.StepOrderCreation, Status: domain.SagaStatusCompensating,
		Payload:              json.RawMessage(`{"cartId":"c","items":[{"q":1,"price":9.5}],"nested":{"a":null}}`),
		History:              json.RawMessage(`[{"step":"INIT","at":"2026-01-01T00:00:00Z"},{"step":"INVENTORY"}]`),
		CompensationAttempts: 3, CreatedAt: created, UpdatedAt: updated,
	}
	must(t, create(tm, repo, ctx, saga))

	got, err := repo.Get(context.Background(), saga.ID)
	must(t, err)
	if got == nil {
		t.Fatal("saga not found")
	}
	if got.ID != saga.ID || got.CartID != saga.CartID || got.UserID != "auth0|full" ||
		got.CurrentStep != domain.StepOrderCreation || got.Status != domain.SagaStatusCompensating ||
		got.CompensationAttempts != 3 {
		t.Errorf("scalar fields differ: %+v", got)
	}
	if got.CustomerID == nil || *got.CustomerID != customerID || got.OrderID == nil || *got.OrderID != orderID {
		t.Errorf("nullable ids differ: customer %v order %v", got.CustomerID, got.OrderID)
	}
	if !got.CreatedAt.Equal(created) || !got.UpdatedAt.Equal(updated) {
		t.Errorf("timestamps %v / %v, want %v / %v", got.CreatedAt, got.UpdatedAt, created, updated)
	}
	jsonEqual(t, "payload", got.Payload, saga.Payload)
	jsonEqual(t, "history", got.History, saga.History)

	// The stored row: column names and the JSONB / uuid / timestamptz types.
	var row struct {
		ID, CartID, CustomerID, OrderID, UserID, CurrentStep, Status string
		Payload, History                                             string
		CompensationAttempts                                         int
		CreatedAt, UpdatedAt                                         time.Time
	}
	must(t, db.Raw(`SELECT id::text AS id, cart_id::text AS cart_id, customer_id::text AS customer_id,
		order_id::text AS order_id, user_id, current_step, status, payload::text AS payload,
		history::text AS history, compensation_attempts, created_at, updated_at
		FROM saga_instances WHERE id = ?`, saga.ID).Scan(&row).Error)
	if row.ID != saga.ID || row.CartID != saga.CartID || row.CustomerID != customerID || row.OrderID != orderID ||
		row.UserID != "auth0|full" || row.CurrentStep != "ORDER_CREATION" || row.Status != "COMPENSATING" ||
		row.CompensationAttempts != 3 || !row.CreatedAt.Equal(created) || !row.UpdatedAt.Equal(updated) {
		t.Errorf("stored row differs: %+v", row)
	}
	jsonEqual(t, "stored payload", []byte(row.Payload), saga.Payload)
	jsonEqual(t, "stored history", []byte(row.History), saga.History)

	// Update (gorm Save) rewrites every column.
	beforeUpdate := time.Now().Add(-time.Minute)
	saga.Status = domain.SagaStatusCompleted
	saga.CurrentStep = domain.StepPayment
	saga.CompensationAttempts = 4
	saga.Payload = json.RawMessage(`{"changed":true}`)
	saga.UserID = ""
	saga.CustomerID, saga.OrderID = nil, nil
	must(t, update(tm, repo, asUser("bob"), saga))
	got, err = repo.Get(context.Background(), saga.ID)
	must(t, err)
	if got.Status != domain.SagaStatusCompleted || got.CurrentStep != domain.StepPayment || got.CompensationAttempts != 4 ||
		got.UserID != "" || got.CustomerID != nil || got.OrderID != nil || got.UpdatedAt.Before(beforeUpdate) ||
		!got.CreatedAt.Equal(created) {
		t.Errorf("after update: %+v", got)
	}
	// Save always restamps updated_at (gorm autoUpdateTime), whatever the caller set.
	jsonEqual(t, "updated payload", got.Payload, []byte(`{"changed":true}`))
}

// The zero values: nil pointers stay NULL, an unknown user is ”, nil JSON is stored as NULL and
// read back as nil, and zero timestamps are stamped by the persistence layer.
func TestCharacterisation_SagaZeroValues(t *testing.T) {
	db, repo, tm := charDB(t)
	saga := &domain.SagaInstance{ID: uuid.NewString(), CartID: uuid.NewString(), CurrentStep: domain.StepInit, Status: domain.SagaStatusPending}
	before := time.Now().Add(-time.Minute)
	must(t, create(tm, repo, context.Background(), saga))

	got, err := repo.Get(context.Background(), saga.ID)
	must(t, err)
	if got.CustomerID != nil || got.OrderID != nil || got.UserID != "" || got.CompensationAttempts != 0 {
		t.Errorf("zero values differ: %+v", got)
	}
	if got.Payload != nil || got.History != nil {
		t.Errorf("nil JSON must read back nil, got %q / %q", got.Payload, got.History)
	}
	if got.CreatedAt.Before(before) || got.UpdatedAt.Before(before) {
		t.Errorf("zero timestamps must be stamped on create, got %v / %v", got.CreatedAt, got.UpdatedAt)
	}
	var nulls struct{ Customer, Order, Payload, History bool }
	must(t, db.Raw(`SELECT customer_id IS NULL AS customer, order_id IS NULL AS "order",
		payload IS NULL AS payload, history IS NULL AS history FROM saga_instances WHERE id = ?`, saga.ID).Scan(&nulls).Error)
	if !nulls.Customer || !nulls.Order || !nulls.Payload || !nulls.History {
		t.Errorf("columns must be NULL: %+v", nulls)
	}

	// Save of a zero UpdatedAt stamps it.
	saga.UpdatedAt = time.Time{}
	must(t, update(tm, repo, context.Background(), saga))
	got, _ = repo.Get(context.Background(), saga.ID)
	if got.UpdatedAt.Before(before) {
		t.Errorf("zero UpdatedAt must be stamped on save, got %v", got.UpdatedAt)
	}
}

func TestCharacterisation_SagaEnumsRoundTrip(t *testing.T) {
	_, repo, tm := charDB(t)
	statuses := []domain.SagaStatus{domain.SagaStatusPending, domain.SagaStatusInProgress, domain.SagaStatusCompleted,
		domain.SagaStatusFailed, domain.SagaStatusCompensating, domain.SagaStatusTimedOut}
	steps := []domain.SagaStep{domain.StepInit, domain.StepInventory, domain.StepPayment, domain.StepOrderCreation}
	for i, st := range statuses {
		saga := &domain.SagaInstance{ID: uuid.NewString(), CartID: uuid.NewString(), CurrentStep: steps[i%len(steps)], Status: st}
		must(t, create(tm, repo, context.Background(), saga))
		got, err := repo.Get(context.Background(), saga.ID)
		must(t, err)
		if got.Status != st || got.CurrentStep != saga.CurrentStep {
			t.Errorf("%s/%s read back as %s/%s", st, saga.CurrentStep, got.Status, got.CurrentStep)
		}
		active, err := repo.GetActiveByCartID(context.Background(), saga.CartID)
		must(t, err)
		if (active != nil) == st.IsTerminal() {
			t.Errorf("status %s: active lookup = %v, terminal = %v", st, active, st.IsTerminal())
		}
	}
}

func TestCharacterisation_SagaAliasRoundTrip(t *testing.T) {
	db, repo, tm := charDB(t)
	saga := &domain.SagaInstance{ID: uuid.NewString(), CartID: uuid.NewString(), CurrentStep: domain.StepInit, Status: domain.SagaStatusPending}
	must(t, create(tm, repo, context.Background(), saga))
	alias := uuid.NewString()
	for i := 0; i < 2; i++ { // idempotent
		must(t, tm.Run(context.Background(), func(ctx context.Context) error { return repo.CreateAlias(ctx, alias, saga.ID) }))
	}
	got, err := repo.GetByAlias(context.Background(), alias)
	must(t, err)
	if got == nil || got.ID != saga.ID {
		t.Fatalf("GetByAlias = %+v, want saga %s", got, saga.ID)
	}
	if none, err := repo.GetByAlias(context.Background(), uuid.NewString()); err != nil || none != nil {
		t.Errorf("unknown alias = %+v, %v; want nil", none, err)
	}
	var row struct{ AliasID, SagaID string }
	must(t, db.Raw(`SELECT alias_id::text AS alias_id, saga_id::text AS saga_id FROM saga_aliases WHERE alias_id = ?`, alias).Scan(&row).Error)
	if row.AliasID != alias || row.SagaID != saga.ID {
		t.Errorf("stored alias %+v", row)
	}
}

func TestCharacterisation_OutboxRoundTrip(t *testing.T) {
	db, repo, tm := charDB(t)
	created := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	full, bare, published := uuid.NewString(), uuid.NewString(), uuid.NewString()
	events := []domain.OutboxEvent{
		{ID: full, Topic: "evt.full", Payload: []byte(`{"a":[1,2,{"b":null}]}`), Headers: []byte(`{"X-User-ID":"auth0|o"}`), Status: "PENDING", CreatedAt: created},
		{ID: bare, Topic: "evt.bare", Payload: []byte(`{}`)}, // no headers, no status, no created_at
		{ID: published, Topic: "evt.pub", Payload: []byte(`[]`), Status: "PUBLISHED", CreatedAt: created},
	}
	saga := &domain.SagaInstance{ID: uuid.NewString(), CartID: uuid.NewString(), CurrentStep: domain.StepInit, Status: domain.SagaStatusPending}
	must(t, tm.Run(context.Background(), func(ctx context.Context) error { return repo.Create(ctx, saga, events) }))

	byID := func(id string) OutboxEventModel {
		var m OutboxEventModel
		must(t, db.First(&m, "id = ?", id).Error)
		return m
	}
	m := byID(full)
	if m.Topic != "evt.full" || m.Status != "PENDING" || m.ProcessedAt != nil || !m.CreatedAt.Equal(created) {
		t.Errorf("full event: %+v", m)
	}
	jsonEqual(t, "full payload", m.Payload, events[0].Payload)
	jsonEqual(t, "full headers", m.Headers, events[0].Headers)

	m = byID(bare)
	if m.Status != "PENDING" {
		t.Errorf("empty status must default to PENDING, got %q", m.Status)
	}
	if m.Headers != nil {
		t.Errorf("absent headers must stay NULL, got %q", m.Headers)
	}
	if m.CreatedAt.IsZero() || m.ProcessedAt != nil {
		t.Errorf("bare event: %+v", m)
	}
	if m = byID(published); m.Status != "PUBLISHED" {
		t.Errorf("explicit status lost: %q", m.Status)
	}

	// Raw shape and processed_at as the relay worker writes it.
	processed := created.Add(time.Second)
	must(t, db.Model(&OutboxEventModel{}).Where("id = ?", full).Updates(map[string]any{"status": StatusPublished, "processed_at": processed}).Error)
	var row struct {
		ID, Topic, Status string
		Headers           *string
		ProcessedAt       *time.Time
	}
	must(t, db.Raw(`SELECT id::text AS id, topic, status, headers::text AS headers, processed_at FROM outbox_events WHERE id = ?`, full).Scan(&row).Error)
	if row.ID != full || row.Topic != "evt.full" || row.Status != "PUBLISHED" || row.Headers == nil || row.ProcessedAt == nil || !row.ProcessedAt.Equal(processed) {
		t.Errorf("stored outbox row: %+v", row)
	}
	var nullHeaders bool
	must(t, db.Raw(`SELECT headers IS NULL FROM outbox_events WHERE id = ?`, bare).Scan(&nullHeaders).Error)
	if !nullHeaders {
		t.Error("bare event headers column must be NULL")
	}

	// Update appends more events to the same outbox.
	more := uuid.NewString()
	must(t, tm.Run(context.Background(), func(ctx context.Context) error {
		return repo.Update(ctx, saga, []domain.OutboxEvent{{ID: more, Topic: "evt.more", Payload: []byte(`{}`)}})
	}))
	if byID(more).Topic != "evt.more" {
		t.Error("event stored by Update lost")
	}
}

// The audit trigger sees the same column names and values as before, attributed to the acting
// user, for inserts and updates of saga and outbox rows.
func TestCharacterisation_AuditRows(t *testing.T) {
	db, repo, tm := charDB(t)
	customerID := uuid.NewString()
	saga := &domain.SagaInstance{ID: uuid.NewString(), CartID: uuid.NewString(), CustomerID: &customerID, UserID: "auth0|a",
		CurrentStep: domain.StepInventory, Status: domain.SagaStatusInProgress, Payload: []byte(`{"p":1}`), History: []byte(`[]`)}
	evt := uuid.NewString()
	must(t, tm.Run(asUser("alice"), func(ctx context.Context) error {
		return repo.Create(ctx, saga, []domain.OutboxEvent{{ID: evt, Topic: "t", Payload: []byte(`{}`)}})
	}))
	saga.Status = domain.SagaStatusCompleted
	must(t, update(tm, repo, asUser("bob"), saga))

	type audit struct{ User, Action, NewData, OldData string }
	read := func(table, id string) []audit {
		var rows []audit
		must(t, db.Raw(`SELECT user_name AS "user", action, COALESCE(new_data::text, '') AS new_data, COALESCE(original_data::text, '') AS old_data
			FROM audit.logged_actions WHERE table_name = ? AND COALESCE(new_data, original_data)->>'id' = ?
			ORDER BY action_tstamp_clk`, table, id).Scan(&rows).Error)
		return rows
	}
	rows := read("saga_instances", saga.ID)
	if len(rows) != 2 || rows[0].User != "alice" || rows[0].Action != "I" || rows[1].User != "bob" || rows[1].Action != "U" {
		t.Fatalf("saga audit rows: %+v", rows)
	}
	var data map[string]any
	must(t, json.Unmarshal([]byte(rows[0].NewData), &data))
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := []string{"cart_id", "compensation_attempts", "created_at", "current_step", "customer_id", "history", "id", "order_id", "payload", "status", "updated_at", "user_id"}
	if len(keys) != len(want) {
		t.Fatalf("audited columns %v, want %v", keys, want)
	}
	for i := range keys {
		if keys[i] != want[i] {
			t.Fatalf("audited columns %v, want %v", keys, want)
		}
	}
	if data["status"] != "IN_PROGRESS" || data["current_step"] != "INVENTORY" || data["user_id"] != "auth0|a" {
		t.Errorf("audited values: %v", data)
	}
	// Only saga_instances carries an audit trigger (migration 000002).
	if out := read("outbox_events", evt); len(out) != 0 {
		t.Errorf("outbox rows are not audited, got %+v", out)
	}
}

// The payment-method token (migration 000011) is kept while the saga can still send it and gone once
// the saga ends: a terminal status drops it on any write, so it never outlives its use. It is not in
// the audit trail at all, which copies whole rows.
func TestCharacterisation_PaymentMethodTokenLifecycle(t *testing.T) {
	db, repo, tm := charDB(t)
	const token = "tok_mock_visa_4242"
	stored := func(id string) (string, bool) {
		var tok *string
		must(t, db.Raw(`SELECT payment_method_token FROM saga_instances WHERE id = ?`, id).Scan(&tok).Error)
		if tok == nil {
			return "", false
		}
		return *tok, true
	}
	saga := &domain.SagaInstance{ID: uuid.NewString(), CartID: uuid.NewString(), CurrentStep: domain.StepInventory,
		Status: domain.SagaStatusInProgress, Payload: []byte(`{}`), History: []byte(`[]`), PaymentMethodToken: token}
	must(t, tm.Run(asUser("alice"), func(ctx context.Context) error { return repo.Create(ctx, saga, nil) }))

	got, err := repo.Get(context.Background(), saga.ID)
	must(t, err)
	if got.PaymentMethodToken != token {
		t.Errorf("token read back = %q, want %q", got.PaymentMethodToken, token)
	}
	if tok, ok := stored(saga.ID); !ok || tok != token {
		t.Errorf("stored token = %q (set %v), want %q", tok, ok, token)
	}

	// A write while the saga runs keeps it; clearing it in the domain clears it in the row.
	saga.CurrentStep = domain.StepPayment
	must(t, update(tm, repo, asUser("bob"), saga))
	if tok, _ := stored(saga.ID); tok != token {
		t.Errorf("token after a non-terminal update = %q, want it kept", tok)
	}
	saga.PaymentMethodToken = ""
	must(t, update(tm, repo, asUser("bob"), saga))
	if _, ok := stored(saga.ID); ok {
		t.Error("an emptied token must be stored as NULL")
	}

	// Every terminal status drops a token that is still set.
	for _, st := range []domain.SagaStatus{domain.SagaStatusCompleted, domain.SagaStatusFailed, domain.SagaStatusTimedOut} {
		s := &domain.SagaInstance{ID: uuid.NewString(), CartID: uuid.NewString(), CurrentStep: domain.StepInventory,
			Status: domain.SagaStatusInProgress, Payload: []byte(`{}`), History: []byte(`[]`), PaymentMethodToken: token}
		must(t, tm.Run(asUser("alice"), func(ctx context.Context) error { return repo.Create(ctx, s, nil) }))
		s.Status, s.PaymentMethodToken = st, token
		must(t, update(tm, repo, asUser("bob"), s))
		if _, ok := stored(s.ID); ok {
			t.Errorf("a %s saga must not keep the token", st)
		}
	}

	// No audit row of any saga holds the column, nor the token.
	var leaked int
	must(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'saga_instances'
		AND (new_data::text LIKE '%payment_method_token%' OR original_data::text LIKE '%payment_method_token%'
		     OR new_data::text LIKE ? OR original_data::text LIKE ?)`, "%"+token+"%", "%"+token+"%").Scan(&leaked).Error)
	if leaked != 0 {
		t.Errorf("%d audit rows carry the payment method token", leaked)
	}
}

const testPaymentToken = "tok_mock_visa_4242"
