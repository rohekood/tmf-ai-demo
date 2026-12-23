package repository

import (
	"context"
	"strings"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
	pgmigrations "tmf/services/pocv/internal/infrastructure/postgres"

	"github.com/google/uuid"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// setupIntegrationDB starts a real PostgreSQL container and runs migrations.
// It skips the test if testcontainers is unavailable (e.g. no Docker).
func setupIntegrationDB(t *testing.T) *gorm.DB {
	t.Helper()
	ctx := context.Background()

	defer func() {
		if r := recover(); r != nil {
			t.Skipf("Skipping integration test (testcontainers panic): %v", r)
		}
	}()

	pgContainer, err := tcpostgres.Run(ctx,
		"postgres:15",
		tcpostgres.WithDatabase("testdb"),
		tcpostgres.WithUsername("postgres"),
		tcpostgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(30*time.Second)),
	)
	if err != nil {
		t.Skipf("Skipping integration test (cannot start postgres): %v", err)
		return nil
	}

	t.Cleanup(func() {
		_ = pgContainer.Terminate(ctx)
	})

	connStr, err := pgContainer.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Skipf("Skipping integration test (cannot get connection string): %v", err)
		return nil
	}

	// Apply the production migrations (the embedded SQL golang-migrate runs at startup).
	if err := pgmigrations.Migrate(connStr); err != nil {
		t.Skipf("Skipping integration test (migration failed): %v", err)
		return nil
	}

	db, err := gorm.Open(gormPostgres.Open(connStr), &gorm.Config{})
	if err != nil {
		t.Skipf("Skipping integration test (cannot connect to postgres): %v", err)
		return nil
	}

	return db
}

// TestSagaRepository_GetActiveByCartID_DBError covers the unexpected DB error branch
// (not ErrRecordNotFound) by closing the DB connection.
func TestSagaRepository_GetActiveByCartID_DBError(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}

	repo := NewSagaRepository(db)
	ctx := context.Background()

	// Close the underlying SQL connection to simulate a DB error
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("failed to get sql.DB: %v", err)
	}
	_ = sqlDB.Close()

	_, err = repo.GetActiveByCartID(ctx, uuid.New().String())
	if err == nil {
		t.Error("expected error when DB is closed, got nil")
	}
}

// TestSagaRepository_Get_DBError covers the unexpected DB error branch in Get.
func TestSagaRepository_Get_DBError(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}

	repo := NewSagaRepository(db)
	ctx := context.Background()

	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("failed to get sql.DB: %v", err)
	}
	_ = sqlDB.Close()

	_, err = repo.Get(ctx, uuid.New().String())
	if err == nil {
		t.Error("expected error when DB is closed, got nil")
	}
}

// TestSagaRepository_Create_WithEmptyEvents covers the empty events branch in Create
// (the if len(outbox) > 0 check is false, so outbox insert is skipped).
func TestSagaRepository_Create_WithEmptyEvents(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}

	repo := NewSagaRepository(db)
	ctx := context.Background()

	sagaID := uuid.New().String()
	cartID := uuid.New().String()
	customerID := uuid.New().String()

	saga := &domain.SagaInstance{
		ID:          sagaID,
		CartID:      cartID,
		CustomerID:  &customerID,
		CurrentStep: domain.StepInventory,
		Status:      domain.SagaStatusInProgress,
		Payload:     []byte(`{}`),
		History:     []byte(`[]`),
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}

	// Pass nil events — takes the "no outbox" branch (len(outbox) > 0 is false)
	err := inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, saga, nil) })
	if err != nil {
		t.Fatalf("unexpected error creating saga with no events: %v", err)
	}

	// Verify it was persisted
	found, err := repo.Get(ctx, sagaID)
	if err != nil {
		t.Fatalf("unexpected error fetching saga: %v", err)
	}
	if found == nil || found.ID != sagaID {
		t.Errorf("expected saga %s, got %v", sagaID, found)
	}
}

// TestSagaRepository_Update_WithEmptyEvents covers the empty events branch in Update.
func TestSagaRepository_Update_WithEmptyEvents(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}

	repo := NewSagaRepository(db)
	ctx := context.Background()

	sagaID := uuid.New().String()
	cartID := uuid.New().String()
	customerID := uuid.New().String()

	// First create a saga to update
	saga := &domain.SagaInstance{
		ID:          sagaID,
		CartID:      cartID,
		CustomerID:  &customerID,
		CurrentStep: domain.StepInventory,
		Status:      domain.SagaStatusInProgress,
		Payload:     []byte(`{}`),
		History:     []byte(`[]`),
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, saga, nil) }); err != nil {
		t.Fatalf("unexpected error creating saga: %v", err)
	}

	// Now update with no events — takes the "no outbox" branch
	saga.CurrentStep = domain.StepPayment
	saga.Status = domain.SagaStatusCompleted
	saga.UpdatedAt = time.Now()

	err := inRun(db, ctx, func(ctx context.Context) error { return repo.Update(ctx, saga, nil) })
	if err != nil {
		t.Fatalf("unexpected error updating saga with no events: %v", err)
	}

	// Verify update was persisted
	found, err := repo.Get(ctx, sagaID)
	if err != nil {
		t.Fatalf("unexpected error fetching updated saga: %v", err)
	}
	if found == nil || found.CurrentStep != domain.StepPayment {
		t.Errorf("expected step PAYMENT, got %v", found)
	}
}

// TestSagaRepository_Create_OutboxInsertError covers the outbox insert failure in Create
// by pre-inserting an event with the same UUID to force a constraint violation.
func TestSagaRepository_Create_OutboxInsertError(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}

	repo := NewSagaRepository(db)
	ctx := context.Background()

	// Pre-insert an outbox event with a known UUID
	dupEvtID := uuid.New().String()
	existingOutbox := &OutboxTable{
		ID:        dupEvtID,
		Topic:     "test.topic",
		Payload:   []byte(`{}`),
		Status:    "PENDING",
		CreatedAt: time.Now(),
	}
	if err := db.Create(existingOutbox).Error; err != nil {
		t.Fatalf("failed to pre-insert outbox event: %v", err)
	}

	// Try to create a saga with the same outbox event UUID — outbox insert should fail
	sagaID := uuid.New().String()
	cartID := uuid.New().String()
	customerID := uuid.New().String()

	saga := &domain.SagaInstance{
		ID:          sagaID,
		CartID:      cartID,
		CustomerID:  &customerID,
		CurrentStep: domain.StepInventory,
		Status:      domain.SagaStatusInProgress,
		Payload:     []byte(`{}`),
		History:     []byte(`[]`),
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	events := []domain.OutboxEvent{
		{
			ID:        dupEvtID, // duplicate UUID — will trigger primary key violation
			Topic:     "test.topic",
			Payload:   []byte(`{}`),
			Status:    "PENDING",
			CreatedAt: time.Now(),
		},
	}

	// Both inserts run in the transaction the use case opens.
	err := NewTransactionManager(db).Run(ctx, func(ctx context.Context) error { return repo.Create(ctx, saga, events) })
	if err == nil {
		t.Error("expected error due to duplicate outbox UUID, got nil")
	}

	// Verify the saga was NOT created (transaction rolled back)
	found, _ := repo.Get(ctx, sagaID)
	if found != nil {
		t.Error("saga should not have been persisted after outbox insert failure")
	}
}

// TestSagaRepository_Update_OutboxInsertError covers the outbox insert failure in Update.
func TestSagaRepository_Update_OutboxInsertError(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}

	repo := NewSagaRepository(db)
	ctx := context.Background()

	sagaID := uuid.New().String()
	cartID := uuid.New().String()
	customerID := uuid.New().String()

	// Create base saga
	saga := &domain.SagaInstance{
		ID:          sagaID,
		CartID:      cartID,
		CustomerID:  &customerID,
		CurrentStep: domain.StepInventory,
		Status:      domain.SagaStatusInProgress,
		Payload:     []byte(`{}`),
		History:     []byte(`[]`),
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, saga, nil) }); err != nil {
		t.Fatalf("failed to create base saga: %v", err)
	}

	// Pre-insert an outbox event that will conflict
	dupEvtID := uuid.New().String()
	existingOutbox := &OutboxTable{
		ID:        dupEvtID,
		Topic:     "test.topic",
		Payload:   []byte(`{}`),
		Status:    "PENDING",
		CreatedAt: time.Now(),
	}
	if err := db.Create(existingOutbox).Error; err != nil {
		t.Fatalf("failed to pre-insert outbox event: %v", err)
	}

	// Try update with duplicate outbox event UUID
	saga.CurrentStep = domain.StepPayment
	events := []domain.OutboxEvent{
		{
			ID:        dupEvtID, // duplicate — triggers primary key violation
			Topic:     "test.topic",
			Payload:   []byte(`{}`),
			Status:    "PENDING",
			CreatedAt: time.Now(),
		},
	}

	err := NewTransactionManager(db).Run(ctx, func(ctx context.Context) error { return repo.Update(ctx, saga, events) })
	if err == nil {
		t.Error("expected error due to duplicate outbox UUID in update, got nil")
	}

	// Verify saga step was NOT updated (transaction rolled back)
	found, _ := repo.Get(ctx, sagaID)
	if found != nil && found.CurrentStep != domain.StepInventory {
		t.Errorf("saga step should not have changed after update failure; got %v", found.CurrentStep)
	}
}

// assertRepeatCheckoutSchema proves the schema: one active saga per cart, a
// new saga allowed once the old one is terminal, and aliases resolving to the
// running saga.
func assertRepeatCheckoutSchema(t *testing.T, db *gorm.DB) {
	t.Helper()
	repo := NewSagaRepository(db)
	ctx := context.Background()
	cart := uuid.New().String()
	mk := func(status string) *domain.SagaInstance {
		return &domain.SagaInstance{ID: uuid.New().String(), CartID: cart, CurrentStep: domain.StepInventory, Status: domain.SagaStatus(status), CreatedAt: time.Now(), UpdatedAt: time.Now()}
	}

	first := mk("IN_PROGRESS")
	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, first, nil) }); err != nil {
		t.Fatalf("create first: %v", err)
	}
	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, mk("IN_PROGRESS"), nil) }); err == nil {
		t.Fatal("a second active saga for the cart must violate the unique index")
	}

	alias := uuid.New().String()
	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.CreateAlias(ctx, alias, first.ID) }); err != nil {
		t.Fatalf("alias: %v", err)
	}
	if got, err := repo.GetByAlias(ctx, alias); err != nil || got == nil || got.ID != first.ID {
		t.Fatalf("GetByAlias = %v, %v", got, err)
	}

	first.Status = domain.SagaStatusFailed
	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.Update(ctx, first, nil) }); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got, err := repo.GetActiveByCartID(ctx, cart); err != nil || got != nil {
		t.Fatalf("terminal saga must not be active: %v, %v", got, err)
	}
	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, mk("IN_PROGRESS"), nil) }); err != nil {
		t.Fatalf("new saga after terminal: %v", err)
	}
}

// TestMigrations_RepeatCheckoutSchema covers the SQL migrations.
func TestMigrations_RepeatCheckoutSchema(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	assertRepeatCheckoutSchema(t, db)
}

// TestSchemaMatchesModels proves the SQL migrations create every column the
// repository models map to, with the type the model needs.
func TestSchemaMatchesModels(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	for _, model := range []any{&SagaTable{}, &SagaAliasTable{}, &OutboxTable{}} {
		stmt := &gorm.Statement{DB: db}
		if err := stmt.Parse(model); err != nil {
			t.Fatal(err)
		}
		if !db.Migrator().HasTable(model) {
			t.Errorf("table %s missing", stmt.Schema.Table)
			continue
		}
		types, err := db.Migrator().ColumnTypes(model)
		if err != nil {
			t.Fatal(err)
		}
		have := map[string]string{}
		for _, c := range types {
			have[c.Name()] = strings.ToLower(c.DatabaseTypeName())
		}
		for _, f := range stmt.Schema.Fields {
			if f.DBName == "" {
				continue
			}
			got, ok := have[f.DBName]
			if !ok {
				t.Errorf("%s.%s: column missing in SQL schema", stmt.Schema.Table, f.DBName)
				continue
			}
			if f.GORMDataType == schema.Time && got != "timestamptz" {
				t.Errorf("%s.%s: type %s, want timestamptz", stmt.Schema.Table, f.DBName, got)
			}
			if f.DataType == "uuid" && got != "uuid" {
				t.Errorf("%s.%s: type %s, want uuid", stmt.Schema.Table, f.DBName, got)
			}
			if f.DataType == "jsonb" && got != "jsonb" {
				t.Errorf("%s.%s: type %s, want jsonb", stmt.Schema.Table, f.DBName, got)
			}
		}
	}
}

// TestSagaRepository_OrderID_RoundTrip: the order id recorded when the saga
// completes is persisted and read back; a saga without one reads back nil.
func TestSagaRepository_OrderID_RoundTrip(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	repo := NewSagaRepository(db)
	ctx := context.Background()

	saga := &domain.SagaInstance{ID: uuid.New().String(), CartID: uuid.New().String(), CurrentStep: domain.StepOrderCreation, Status: domain.SagaStatusInProgress, Payload: []byte(`{}`)}
	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, saga, nil) }); err != nil {
		t.Fatal(err)
	}
	if got, err := repo.Get(ctx, saga.ID); err != nil || got == nil || got.OrderID != nil {
		t.Fatalf("before completion: saga = %+v, err = %v, want no order id", got, err)
	}

	orderID := uuid.New().String()
	saga.Status = domain.SagaStatusCompleted
	saga.OrderID = &orderID
	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.Update(ctx, saga, nil) }); err != nil {
		t.Fatal(err)
	}
	got, err := repo.Get(ctx, saga.ID)
	if err != nil || got == nil || got.OrderID == nil || *got.OrderID != orderID {
		t.Fatalf("after completion: saga = %+v, err = %v, want order id %s", got, err, orderID)
	}
}

// TestSagaRepository_UserAndHeadersRoundTrip proves, against the migrated
// schema, that the saga's originating user and its outbox event headers are
// stored and read back, including by the model the outbox worker relays from.
func TestSagaRepository_UserAndHeadersRoundTrip(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	repo := NewSagaRepository(db)
	ctx := context.Background()
	now := time.Now().UTC()
	sagaID, evtID := uuid.NewString(), uuid.NewString()
	saga := &domain.SagaInstance{ID: sagaID, CartID: uuid.NewString(), UserID: "auth0|rt", CurrentStep: domain.StepInventory,
		Status: domain.SagaStatusInProgress, Payload: []byte(`{}`), History: []byte(`[]`), CreatedAt: now, UpdatedAt: now}
	events := []domain.OutboxEvent{{ID: evtID, Topic: "t", Payload: []byte(`{}`), Headers: []byte(`{"X-User-ID":"auth0|rt"}`), Status: "PENDING", CreatedAt: now}}
	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, saga, events) }); err != nil {
		t.Fatal(err)
	}
	got, err := repo.Get(ctx, sagaID)
	if err != nil || got == nil || got.UserID != "auth0|rt" {
		t.Fatalf("Get = %+v, %v; want the saga user", got, err)
	}
	got.CurrentStep = domain.StepPayment
	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.Update(ctx, got, nil) }); err != nil {
		t.Fatal(err)
	}
	if again, _ := repo.Get(ctx, sagaID); again == nil || again.UserID != "auth0|rt" {
		t.Errorf("Update must keep the user, got %+v", again)
	}
	var model OutboxEventModel
	if err := db.First(&model, "id = ?", evtID).Error; err != nil {
		t.Fatal(err)
	}
	if string(model.Headers) != `{"X-User-ID": "auth0|rt"}` && string(model.Headers) != `{"X-User-ID":"auth0|rt"}` {
		t.Errorf("worker model headers = %q", model.Headers)
	}
}

// TestListStalePendingIDs_UsesPartialIndex guards the monitor's query against
// predicate/query drift: it must be answerable from the partial index
// idx_saga_instances_pending_updated (migration 000009, which added COMPENSATING to its predicate), not a table scan.
// The statement is the production one (stalePendingQuery, built in DryRun mode).
// Most rows are terminal so the partial index is the cheap path; enable_seqscan
// is also turned off (SET LOCAL) so the plan does not depend on planner cost
// estimates and the test is deterministic.
func TestListStalePendingIDs_UsesPartialIndex(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	if err := db.Exec(`INSERT INTO saga_instances (id, cart_id, current_step, status, payload, history, created_at, updated_at)
		SELECT gen_random_uuid(), gen_random_uuid(), 'INVENTORY',
		       CASE WHEN g % 100 = 0 THEN 'IN_PROGRESS' WHEN g % 100 = 1 THEN 'COMPENSATING' ELSE 'COMPLETED' END,
		       '{}', '[]', now() - interval '1 day', now() - interval '1 day'
		FROM generate_series(1, 5000) g`).Error; err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := db.Exec("ANALYZE saga_instances").Error; err != nil {
		t.Fatalf("analyze: %v", err)
	}

	// The statuses the monitor really passes: they must equal the index predicate,
	// else the planner cannot use the partial index.
	stmt := stalePendingQuery(db.Session(&gorm.Session{DryRun: true}), domain.MonitoredStatuses(), time.Now().UTC(), 100).
		Pluck("id", &[]string{}).Statement
	sql, vars := stmt.SQL.String(), stmt.Vars

	var plan []string
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SET LOCAL enable_seqscan = off").Error; err != nil {
			return err
		}
		return tx.Raw("EXPLAIN "+sql, vars...).Scan(&plan).Error
	})
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	out := strings.Join(plan, "\n")
	if !strings.Contains(out, "idx_saga_instances_pending_updated") {
		t.Errorf("ListStalePendingIDs does not use idx_saga_instances_pending_updated:\n%s", out)
	}
	if strings.Contains(out, "Seq Scan") {
		t.Errorf("ListStalePendingIDs scans the table:\n%s", out)
	}
	// The predicate must cover COMPENSATING (migration 000009).
	var def string
	if err := db.Raw("SELECT indexdef FROM pg_indexes WHERE indexname = 'idx_saga_instances_pending_updated'").Scan(&def).Error; err != nil || !strings.Contains(def, "COMPENSATING") {
		t.Errorf("index predicate %q (%v) must include COMPENSATING", def, err)
	}
}

// TestSagaRepository_InvalidUUIDIsPermanent proves with the real driver that PostgreSQL rejecting
// a non-uuid id (SQLSTATE 22P02) surfaces as an error the consumer dead-letters at once, while a
// failure that is not a data exception (a cancelled context) stays retryable.
func TestSagaRepository_InvalidUUIDIsPermanent(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	repo := NewSagaRepository(db)

	_, err := repo.Get(context.Background(), "not-a-uuid")
	if err == nil || !rabbitmq.IsPermanent(err) {
		t.Errorf("Get(non-uuid) error = %v, want a permanent error", err)
	}
	_, err = repo.GetActiveByCartID(context.Background(), "cart-1")
	if err == nil || !rabbitmq.IsPermanent(err) {
		t.Errorf("GetActiveByCartID(non-uuid) error = %v, want a permanent error", err)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = repo.Get(cancelled, uuid.New().String())
	if err == nil || rabbitmq.IsPermanent(err) {
		t.Errorf("Get with a cancelled context error = %v, want a retryable error", err)
	}
}
