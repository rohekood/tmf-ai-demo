package repository

import (
	"context"
	"testing"
	"time"

	"tmf/services/pocv/internal/core/domain"

	"gorm.io/gorm"
)

func setupTestDB(t *testing.T) *gorm.DB {
	db, err := openSQLite("file::memory:?cache=shared")
	if err != nil {
		t.Fatalf("Failed to open test database: %v", err)
	}
	err = db.AutoMigrate(&SagaTable{}, &SagaAliasTable{}, &OutboxTable{})
	if err != nil {
		t.Fatalf("Failed to migrate test database: %v", err)
	}
	return db
}

func TestSagaRepository_GetActiveByCartID(t *testing.T) {
	db := setupTestDB(t)
	repo := NewSagaRepository(db)
	ctx := context.Background()

	// Setup data
	customerID := "cust-1"
	dao := &SagaTable{
		ID:          "saga-1",
		CartID:      "cart-1",
		CustomerID:  &customerID,
		CurrentStep: "INVENTORY",
		Status:      "IN_PROGRESS",
		Payload:     []byte(`{}`),
		History:     []byte(`[]`),
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	db.Create(dao)

	t.Run("found", func(t *testing.T) {
		res, err := repo.GetActiveByCartID(ctx, "cart-1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res == nil || res.ID != "saga-1" {
			t.Errorf("expected saga-1, got %v", res)
		}
	})

	t.Run("not found", func(t *testing.T) {
		res, err := repo.GetActiveByCartID(ctx, "cart-2")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res != nil {
			t.Errorf("expected nil, got %v", res)
		}
	})

	// Inject custom context with tx
	tx := db.Begin()
	ctxTx := WithTx(ctx, tx)
	t.Run("with transaction context", func(t *testing.T) {
		res, err := repo.GetActiveByCartID(ctxTx, "cart-1")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res == nil || res.ID != "saga-1" {
			t.Errorf("expected saga-1, got %v", res)
		}
	})
	tx.Commit()
}

func TestSagaRepository_Create(t *testing.T) {
	db := setupTestDB(t)
	repo := NewSagaRepository(db)
	ctx := context.Background()

	customerID := "cust-1"
	saga := &domain.SagaInstance{
		ID:          "saga-2",
		CartID:      "cart-2",
		CustomerID:  &customerID,
		UserID:      "auth0|u2",
		CurrentStep: domain.StepInventory,
		Status:      domain.SagaStatusInProgress,
		Payload:     []byte(`{}`),
		History:     []byte(`[]`),
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}

	events := []domain.OutboxEvent{
		{
			ID:        "evt-1",
			Topic:     "test",
			Payload:   []byte(`{}`),
			Headers:   []byte(`{"X-User-ID":"auth0|u2"}`),
			Status:    "PENDING",
			CreatedAt: time.Now(),
		},
	}

	err := inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, saga, events) })
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify saga
	var dbSaga SagaTable
	if err := db.First(&dbSaga, "id = ?", "saga-2").Error; err != nil {
		t.Fatalf("failed to find created saga: %v", err)
	}

	// Verify outbox
	var dbOutbox OutboxTable
	if err := db.First(&dbOutbox, "id = ?", "evt-1").Error; err != nil {
		t.Fatalf("failed to find created outbox event: %v", err)
	}
	// Round trip: the originating user and the event headers survive the store.
	if dbSaga.UserID != "auth0|u2" {
		t.Errorf("saga user id = %q, want auth0|u2", dbSaga.UserID)
	}
	if got, err := repo.Get(ctx, "saga-2"); err != nil || got == nil || got.UserID != "auth0|u2" {
		t.Errorf("Get must return the saga user, got %+v, %v", got, err)
	}
	if string(dbOutbox.Headers) != `{"X-User-ID":"auth0|u2"}` {
		t.Errorf("outbox headers = %q, want X-User-ID persisted", dbOutbox.Headers)
	}
}

func TestSagaRepository_Get(t *testing.T) {
	db := setupTestDB(t)
	repo := NewSagaRepository(db)
	ctx := context.Background()

	dao := &SagaTable{
		ID:          "saga-3",
		CartID:      "cart-3",
		CurrentStep: "INVENTORY",
		Status:      "IN_PROGRESS",
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	db.Create(dao)

	res, err := repo.Get(ctx, "saga-3")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res == nil || res.ID != "saga-3" {
		t.Errorf("expected saga-3, got %v", res)
	}

	// Not found
	res, err = repo.Get(ctx, "saga-not-found")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res != nil {
		t.Errorf("expected nil, got %v", res)
	}
}

func TestDBFromContext(t *testing.T) {
	db := setupTestDB(t)
	tx := db.Begin()
	defer tx.Rollback()

	if got, ok := DBFromContext(context.Background()); ok || got != nil {
		t.Fatalf("expected no transaction in background context, got %v, %v", got, ok)
	}

	ctx := WithTx(context.Background(), tx)
	got, ok := DBFromContext(ctx)
	if !ok {
		t.Fatal("expected transaction in typed context")
	}
	if got != tx {
		t.Fatalf("expected same transaction pointer")
	}
}

func TestSagaRepository_Update(t *testing.T) {
	db := setupTestDB(t)
	repo := NewSagaRepository(db)
	ctx := context.Background()

	dao := &SagaTable{
		ID:          "saga-4",
		CartID:      "cart-4",
		CurrentStep: "INVENTORY",
		Status:      "IN_PROGRESS",
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	db.Create(dao)

	saga := &domain.SagaInstance{
		ID:          "saga-4",
		CartID:      "cart-4",
		CurrentStep: domain.StepPayment,
		Status:      domain.SagaStatusCompleted,
		Payload:     []byte(`{}`),
		History:     []byte(`[]`),
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}

	events := []domain.OutboxEvent{
		{
			ID:        "evt-2",
			Topic:     "test",
			Payload:   []byte(`{}`),
			Status:    "PENDING",
			CreatedAt: time.Now(),
		},
	}

	err := inRun(db, ctx, func(ctx context.Context) error { return repo.Update(ctx, saga, events) })
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Verify saga
	var dbSaga SagaTable
	if err := db.First(&dbSaga, "id = ?", "saga-4").Error; err != nil {
		t.Fatalf("failed to find updated saga: %v", err)
	}
	if dbSaga.CurrentStep != "PAYMENT" || dbSaga.Status != "COMPLETED" {
		t.Errorf("saga not updated properly")
	}

	// Verify outbox
	var dbOutbox OutboxTable
	if err := db.First(&dbOutbox, "id = ?", "evt-2").Error; err != nil {
		t.Fatalf("failed to find created outbox event: %v", err)
	}
}

func TestSagaRepository_CreateAndUpdate_WithoutOutbox(t *testing.T) {
	db := setupTestDB(t)
	repo := NewSagaRepository(db)
	ctx := context.Background()

	var initialOutboxCount int64
	if err := db.Model(&OutboxTable{}).Count(&initialOutboxCount).Error; err != nil {
		t.Fatalf("failed to count initial outbox rows: %v", err)
	}

	saga := &domain.SagaInstance{
		ID:          "saga-no-outbox",
		CartID:      "cart-no-outbox",
		CurrentStep: domain.StepInventory,
		Status:      domain.SagaStatusInProgress,
		Payload:     []byte(`{}`),
		History:     []byte(`[]`),
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}

	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, saga, nil) }); err != nil {
		t.Fatalf("unexpected create error without outbox: %v", err)
	}

	var created SagaTable
	if err := db.First(&created, "id = ?", saga.ID).Error; err != nil {
		t.Fatalf("failed to load created saga: %v", err)
	}

	var outboxCount int64
	if err := db.Model(&OutboxTable{}).Count(&outboxCount).Error; err != nil {
		t.Fatalf("failed to count outbox rows: %v", err)
	}
	if outboxCount != initialOutboxCount {
		t.Fatalf("expected outbox count to remain %d, got %d", initialOutboxCount, outboxCount)
	}

	saga.CurrentStep = domain.StepPayment
	saga.Status = domain.SagaStatusCompleted
	saga.UpdatedAt = time.Now()

	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.Update(ctx, saga, nil) }); err != nil {
		t.Fatalf("unexpected update error without outbox: %v", err)
	}

	var updated SagaTable
	if err := db.First(&updated, "id = ?", saga.ID).Error; err != nil {
		t.Fatalf("failed to load updated saga: %v", err)
	}
	if updated.CurrentStep != string(domain.StepPayment) || updated.Status != string(domain.SagaStatusCompleted) {
		t.Fatalf("expected updated saga state, got step=%s status=%s", updated.CurrentStep, updated.Status)
	}

	if err := db.Model(&OutboxTable{}).Count(&outboxCount).Error; err != nil {
		t.Fatalf("failed to count outbox rows after update: %v", err)
	}
	if outboxCount != initialOutboxCount {
		t.Fatalf("expected outbox count to remain %d after update, got %d", initialOutboxCount, outboxCount)
	}
}

func TestSagaRepository_GetActiveByCartID_IgnoresTerminal(t *testing.T) {
	db := setupTestDB(t)
	repo := NewSagaRepository(db)
	ctx := context.Background()
	now := time.Now()
	for i, st := range []string{"COMPLETED", "FAILED", "TIMED_OUT", "COMPENSATING"} {
		db.Create(&SagaTable{ID: "term-" + st, CartID: "cart-term-" + st, CurrentStep: "PAYMENT", Status: st, CreatedAt: now.Add(time.Duration(i)), UpdatedAt: now})
	}
	for _, c := range []struct {
		st     string
		active bool
	}{{"COMPLETED", false}, {"FAILED", false}, {"TIMED_OUT", false}, {"COMPENSATING", true}} {
		res, err := repo.GetActiveByCartID(ctx, "cart-term-"+c.st)
		if err != nil {
			t.Fatalf("%s: %v", c.st, err)
		}
		if (res != nil) != c.active {
			t.Errorf("%s: active = %v, want %v", c.st, res != nil, c.active)
		}
	}
}

func TestSagaRepository_Aliases(t *testing.T) {
	db := setupTestDB(t)
	repo := NewSagaRepository(db)
	ctx := context.Background()
	db.Create(&SagaTable{ID: "real-saga", CartID: "cart-alias", CurrentStep: "INVENTORY", Status: "IN_PROGRESS", CreatedAt: time.Now(), UpdatedAt: time.Now()})

	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.CreateAlias(ctx, "alias-1", "real-saga") }); err != nil {
		t.Fatalf("CreateAlias: %v", err)
	}
	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.CreateAlias(ctx, "alias-1", "real-saga") }); err != nil {
		t.Fatalf("CreateAlias must be idempotent: %v", err)
	}
	got, err := repo.GetByAlias(ctx, "alias-1")
	if err != nil || got == nil || got.ID != "real-saga" {
		t.Fatalf("GetByAlias = %v, %v", got, err)
	}
	if got, err := repo.GetByAlias(ctx, "missing"); err != nil || got != nil {
		t.Errorf("GetByAlias(missing) = %v, %v", got, err)
	}
}

// setupPrivateTestDB returns an in-memory database no other test shares, for
// tests that break the schema on purpose.
func setupPrivateTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := openSQLite("file:" + t.Name() + "?mode=memory&cache=shared")
	if err != nil {
		t.Fatalf("Failed to open test database: %v", err)
	}
	return db
}

func TestSagaRepository_GetByAlias_DBError(t *testing.T) {
	repo := NewSagaRepository(setupPrivateTestDB(t)) // no tables at all
	if _, err := repo.GetByAlias(context.Background(), "x"); err == nil {
		t.Error("expected error when the alias table is missing")
	}
}

func TestSagaRepository_Update_SaveError(t *testing.T) {
	db := setupPrivateTestDB(t) // no tables at all
	repo := NewSagaRepository(db)
	err := inRun(db, context.Background(), func(ctx context.Context) error {
		return repo.Update(ctx, &domain.SagaInstance{ID: "x", CartID: "c"}, nil)
	})
	if err == nil {
		t.Error("expected save error when table is missing")
	}
}

func TestSagaRepository_GetForUpdate_And_Run(t *testing.T) {
	db := setupTestDB(t)
	repo := NewSagaRepository(db)
	ctx := context.Background()
	db.Create(&SagaTable{ID: "lock-1", CartID: "cart-lock", CurrentStep: "INVENTORY", Status: "IN_PROGRESS", CreatedAt: time.Now(), UpdatedAt: time.Now()})

	err := NewTransactionManager(db).Run(ctx, func(ctx context.Context) error {
		if _, ok := DBFromContext(ctx); !ok {
			t.Error("Run must hand fn a context carrying the transaction")
		}
		got, err := repo.GetForUpdate(ctx, "lock-1")
		if err != nil || got == nil || got.ID != "lock-1" {
			t.Errorf("GetForUpdate = %v, %v", got, err)
		}
		missing, err := repo.GetForUpdate(ctx, "missing")
		if err != nil || missing != nil {
			t.Errorf("GetForUpdate(missing) = %v, %v", missing, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSagaRepository_GetForUpdate_DBError(t *testing.T) {
	repo := NewSagaRepository(setupPrivateTestDB(t)) // no tables at all
	if _, err := repo.GetForUpdate(context.Background(), "x"); err == nil {
		t.Error("expected a database error")
	}
}

func TestSagaRepository_ListStalePendingIDs(t *testing.T) {
	db := setupTestDB(t)
	repo := NewSagaRepository(db)
	ctx := context.Background()
	now := time.Now().UTC()
	for _, r := range []struct {
		id, status string
		age        time.Duration
	}{
		{"stale-old", "IN_PROGRESS", 3 * time.Hour},
		{"stale-new", "PENDING", 10 * time.Minute},
		{"fresh", "IN_PROGRESS", time.Minute},
		{"stale-done", "COMPLETED", 5 * time.Hour},
		{"stale-comp", "COMPENSATING", 5 * time.Hour},
	} {
		db.Create(&SagaTable{ID: r.id, CartID: "cart-" + r.id, CurrentStep: "INVENTORY", Status: r.status, CreatedAt: now.Add(-r.age), UpdatedAt: now.Add(-r.age)})
	}
	pending := []domain.SagaStatus{domain.SagaStatusPending, domain.SagaStatusInProgress}

	ids, err := repo.ListStalePendingIDs(ctx, pending, now.Add(-5*time.Minute), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0] != "stale-old" || ids[1] != "stale-new" {
		t.Errorf("ids = %v, want [stale-old stale-new] oldest first", ids)
	}
	if ids, _ = repo.ListStalePendingIDs(ctx, pending, now.Add(-5*time.Minute), 1); len(ids) != 1 {
		t.Errorf("limit 1 returned %v", ids)
	}

	sqlDB, _ := db.DB()
	_ = sqlDB.Close()
	if _, err := repo.ListStalePendingIDs(ctx, pending, now, 1); err == nil {
		t.Error("expected an error on a closed database")
	}
}

func TestSagaRepository_ListHeld(t *testing.T) {
	db := setupTestDB(t)
	repo := NewSagaRepository(db)
	ctx := context.Background()
	for _, r := range []struct{ id, status string }{
		{"h-3", "HELD"}, {"h-1", "HELD"}, {"h-2", "HELD"}, {"i-1", "IN_PROGRESS"}, {"f-1", "FAILED"},
	} {
		db.Create(&SagaTable{ID: r.id, CartID: "cart-" + r.id, CurrentStep: "ORDER_HOLD", Status: r.status, History: []byte(`[{"event":"credit-review-held"}]`)})
	}

	page, err := repo.ListHeld(ctx, "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(page) != 2 || page[0].ID != "h-1" || page[1].ID != "h-2" || string(page[0].History) != `[{"event":"credit-review-held"}]` {
		t.Fatalf("first page = %v, want h-1 and h-2 (HELD only, in id order, with history)", page)
	}
	page, err = repo.ListHeld(ctx, "h-2", 2)
	if err != nil || len(page) != 1 || page[0].ID != "h-3" {
		t.Fatalf("second page = %v, %v, want h-3", page, err)
	}
	if page, err = repo.ListHeld(ctx, "h-3", 2); err != nil || len(page) != 0 {
		t.Fatalf("last page = %v, %v, want empty", page, err)
	}

	sqlDB, _ := db.DB()
	_ = sqlDB.Close()
	if _, err := repo.ListHeld(ctx, "", 1); err == nil {
		t.Error("expected an error on a closed database")
	}
}

// inRun runs fn the way every production write path does: in one TransactionManager.Run
// transaction, which is also what sets the audit user. A repository write on a bare context is
// refused (see write_guard_test.go).
func inRun(db *gorm.DB, ctx context.Context, fn func(ctx context.Context) error) error {
	return NewTransactionManager(db).Run(ctx, fn)
}

func TestSagaRepository_GetCompletedByCartID(t *testing.T) {
	db := setupPrivateTestDB(t)
	if err := db.AutoMigrate(&SagaTable{}); err != nil {
		t.Fatal(err)
	}
	repo := NewSagaRepository(db)
	ctx := context.Background()
	for id, row := range map[string][2]string{
		"s-done": {"cart-done", "COMPLETED"}, "s-run": {"cart-run", "IN_PROGRESS"}, "s-fail": {"cart-fail", "FAILED"},
	} {
		db.Create(&SagaTable{ID: id, CartID: row[0], Status: row[1], CurrentStep: "INVENTORY", Payload: []byte(`{}`), History: []byte(`[]`), CreatedAt: time.Now(), UpdatedAt: time.Now()})
	}
	if got, err := repo.GetCompletedByCartID(ctx, "cart-done"); err != nil || got == nil || got.ID != "s-done" {
		t.Errorf("completed cart: %v, %v", got, err)
	}
	for _, cart := range []string{"cart-run", "cart-fail", "cart-none"} {
		if got, err := repo.GetCompletedByCartID(ctx, cart); err != nil || got != nil {
			t.Errorf("%s: %v, %v, want nil", cart, got, err)
		}
	}
	empty, err := openSQLite("file:" + t.Name() + "_empty?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewSagaRepository(empty).GetCompletedByCartID(ctx, "x"); err == nil {
		t.Error("expected a database error without tables")
	}
}
