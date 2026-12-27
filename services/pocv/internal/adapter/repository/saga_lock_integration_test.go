package repository

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tmf/services/pocv/internal/core/domain"
	"tmf/services/pocv/internal/core/ports"
	"tmf/services/pocv/internal/usecase"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// TestSagaHandlers_ConcurrentRedelivery_EmitOneCommand redelivers the same reply
// to many consumers at once. Without a row lock every goroutine reads the saga
// still in the old state and each one emits its outbox event; with SELECT FOR
// UPDATE the handlers serialise and only the first one transitions the saga.
//
// A missing lock must fail reliably, not by scheduling luck: many workers are
// parked on a barrier that is released only once all of them are ready, and the
// race is repeated on fresh sagas, so a single lucky run cannot hide it.
func TestSagaHandlers_ConcurrentRedelivery_EmitOneCommand(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	repo := NewSagaRepository(db)
	uc := usecase.NewSagaUseCase(repo, NewTransactionManager(db), nil)
	ctx := context.Background()

	const (
		workers    = 32
		iterations = 5
	)
	cases := []struct {
		name       string
		step       string
		status     string
		handle     func(string) error
		topic      string
		wantStep   string
		wantStatus string
		wantEvents int64 // topic events expected for the saga
		// wantLog, when set, is a log message every delivery must emit: it proves
		// which layer handled the reply, not only the end state.
		wantLog string
	}{
		{"inventory reserved", "INVENTORY", "IN_PROGRESS", func(id string) error { return uc.HandleInventoryReserved(ctx, id) }, "cmd.payment.transaction.authorize", "PAYMENT", "IN_PROGRESS", 1, ""},
		{"payment authorized", "PAYMENT", "IN_PROGRESS", func(id string) error { return uc.HandlePaymentAuthorized(ctx, id) }, "cmd.order.management.create", "ORDER_CREATION", "IN_PROGRESS", 1, ""},
		{"inventory released", "PAYMENT", "COMPENSATING", func(id string) error { return uc.HandleInventoryReleased(ctx, id) }, "evt.order.saga.status.changed", "PAYMENT", "FAILED", 1, ""},
		{"inventory failed", "INVENTORY", "IN_PROGRESS", func(id string) error { return uc.HandleInventoryFailed(ctx, id) }, "evt.order.saga.status.changed", "INVENTORY", "FAILED", 1, ""},
		{"payment declined", "PAYMENT", "IN_PROGRESS", func(id string) error { return uc.HandlePaymentDeclined(ctx, id, "") }, "cmd.inventory.resource.release", "PAYMENT", "COMPENSATING", 1, ""},
		{"order created", "ORDER_CREATION", "IN_PROGRESS", func(id string) error { return uc.HandleOrderCreated(ctx, id, uuid.New().String()) }, "evt.order.saga.status.changed", "ORDER_CREATION", "COMPLETED", 1, ""},
		// Replies that arrive concurrently for a saga that no longer expects them
		// change nothing and queue nothing.
		{"inventory reserved while failed", "INVENTORY", "FAILED", func(id string) error { return uc.HandleInventoryReserved(ctx, id) }, "cmd.payment.transaction.authorize", "INVENTORY", "FAILED", 0, ""},
		{"inventory reserved while compensating", "INVENTORY", "COMPENSATING", func(id string) error { return uc.HandleInventoryReserved(ctx, id) }, "cmd.payment.transaction.authorize", "INVENTORY", "COMPENSATING", 0, ""},
		{"inventory reserved while completed", "INVENTORY", "COMPLETED", func(id string) error { return uc.HandleInventoryReserved(ctx, id) }, "cmd.payment.transaction.authorize", "INVENTORY", "COMPLETED", 0, ""},
		{"payment authorized while failed", "PAYMENT", "FAILED", func(id string) error { return uc.HandlePaymentAuthorized(ctx, id) }, "cmd.order.management.create", "PAYMENT", "FAILED", 0, ""},
		{"payment authorized while compensating", "PAYMENT", "COMPENSATING", func(id string) error { return uc.HandlePaymentAuthorized(ctx, id) }, "cmd.order.management.create", "PAYMENT", "COMPENSATING", 0, ""},
		{"payment authorized while completed", "PAYMENT", "COMPLETED", func(id string) error { return uc.HandlePaymentAuthorized(ctx, id) }, "cmd.order.management.create", "PAYMENT", "COMPLETED", 0, ""},
		{"payment declined after failed", "PAYMENT", "FAILED", func(id string) error { return uc.HandlePaymentDeclined(ctx, id, "") }, "cmd.inventory.resource.release", "PAYMENT", "FAILED", 0, ""},
		{"payment declined while compensating", "PAYMENT", "COMPENSATING", func(id string) error { return uc.HandlePaymentDeclined(ctx, id, "") }, "cmd.inventory.resource.release", "PAYMENT", "COMPENSATING", 0, ""},
		{"payment declined while completed", "PAYMENT", "COMPLETED", func(id string) error { return uc.HandlePaymentDeclined(ctx, id, "") }, "cmd.inventory.resource.release", "PAYMENT", "COMPLETED", 0, ""},
		// A decline for a TIMED_OUT saga is turned away by inLockedTx's late-reply
		// branch, before the handler runs. The warning pins that branch: without
		// it the handler's own guard would still leave the saga unchanged, so the
		// end state alone cannot tell the layers apart. (The handler guard for a
		// TIMED_OUT saga is pinned by a usecase unit test.)
		{"payment declined while timed out (late-reply branch)", "PAYMENT", "TIMED_OUT", func(id string) error { return uc.HandlePaymentDeclined(ctx, id, "") }, "cmd.inventory.resource.release", "PAYMENT", "TIMED_OUT", 0, "Ignoring reply for timed-out saga"},
		{"inventory failed after failed", "INVENTORY", "FAILED", func(id string) error { return uc.HandleInventoryFailed(ctx, id) }, "evt.order.saga.status.changed", "INVENTORY", "FAILED", 0, ""},
		{"order created after completed", "ORDER_CREATION", "COMPLETED", func(id string) error { return uc.HandleOrderCreated(ctx, id, uuid.New().String()) }, "evt.order.saga.status.changed", "ORDER_CREATION", "COMPLETED", 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			if tc.wantLog != "" {
				prev := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
				t.Cleanup(func() { slog.SetDefault(prev) })
			}
			for iter := 0; iter < iterations; iter++ {
				id := uuid.New().String()
				now := time.Now()
				if err := db.Create(&SagaTable{ID: id, CartID: uuid.New().String(), CurrentStep: tc.step, Status: tc.status, Payload: []byte(`{"totalPriceAmount":10}`), PaymentMethodToken: func() *string { v := testPaymentToken; return &v }(), CreatedAt: now, UpdatedAt: now}).Error; err != nil {
					t.Fatal(err)
				}

				start := make(chan struct{})
				errs := make(chan error, workers)
				var ready, wg sync.WaitGroup
				for i := 0; i < workers; i++ {
					ready.Add(1)
					wg.Add(1)
					go func() {
						defer wg.Done()
						ready.Done()
						<-start
						errs <- tc.handle(id)
					}()
				}
				ready.Wait() // every worker is parked on the barrier
				close(start)
				wg.Wait()
				close(errs)
				for err := range errs {
					if err != nil {
						t.Errorf("iteration %d: handler error: %v", iter, err)
					}
				}

				var saga SagaTable
				if err := db.First(&saga, "id = ?", id).Error; err != nil || saga.CurrentStep != tc.wantStep || saga.Status != tc.wantStatus {
					t.Fatalf("iteration %d: saga = %+v, %v; want step %s, status %s", iter, saga, err, tc.wantStep, tc.wantStatus)
				}
				var n int64
				db.Model(&OutboxTable{}).Where("topic = ? AND payload->>'sagaId' = ?", tc.topic, id).Count(&n)
				if n != tc.wantEvents {
					t.Errorf("iteration %d: %s events = %d, want exactly %d", iter, tc.topic, n, tc.wantEvents)
				}
			}
			if tc.wantLog != "" {
				if got, want := strings.Count(logs.String(), tc.wantLog), workers*iterations; got != want {
					t.Errorf("%q logged %d times, want once per delivery (%d)", tc.wantLog, got, want)
				}
			}
		})
	}
}

// TestSagaRepository_Create_ActiveCartSlotTaken proves the unique violation on the
// cart's active slot is reported as domain.ErrActiveSagaExists, while a duplicate
// primary key (another unique violation) is not.
func TestSagaRepository_Create_ActiveCartSlotTaken(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	repo := NewSagaRepository(db)
	ctx := context.Background()
	cart := uuid.New().String()
	first := &domain.SagaInstance{ID: uuid.New().String(), CartID: cart, Status: domain.SagaStatusInProgress, CurrentStep: domain.StepInventory, Payload: []byte(`{}`)}
	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, first, nil) }); err != nil {
		t.Fatal(err)
	}

	second := &domain.SagaInstance{ID: uuid.New().String(), CartID: cart, Status: domain.SagaStatusInProgress, CurrentStep: domain.StepInventory, Payload: []byte(`{}`)}
	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, second, nil) }); !errors.Is(err, domain.ErrActiveSagaExists) {
		t.Errorf("second active saga for the cart: err = %v, want ErrActiveSagaExists", err)
	}

	samePK := &domain.SagaInstance{ID: first.ID, CartID: uuid.New().String(), Status: domain.SagaStatusInProgress, CurrentStep: domain.StepInventory, Payload: []byte(`{}`)}
	err := inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, samePK, nil) })
	if err == nil || errors.Is(err, domain.ErrActiveSagaExists) {
		t.Errorf("duplicate primary key: err = %v, want a plain error", err)
	}
}

// failingCartClient fails the test if the cart is fetched: a command that must be
// recognised as a redelivery never reaches the cart service.
type failingCartClient struct{ t *testing.T }

func (c failingCartClient) GetCart(_ context.Context, cartID string) (map[string]any, error) {
	c.t.Helper()
	c.t.Fatalf("cart client called for cart %s: the redelivered command must not start a new saga", cartID)
	return nil, nil
}

// TestStartSaga_RedeliveredAliasAfterTerminal: a repeat checkout is folded into the
// running saga through an alias; when that saga has finished, a redelivery of the
// aliased command must not start a new saga.
func TestStartSaga_RedeliveredAliasAfterTerminal(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	repo := NewSagaRepository(db)
	uc := usecase.NewSagaUseCase(repo, NewTransactionManager(db), failingCartClient{t})
	ctx := context.Background()
	cart := uuid.New().String()
	running := &domain.SagaInstance{ID: uuid.New().String(), CartID: cart, Status: domain.SagaStatusInProgress, CurrentStep: domain.StepInventory, Payload: []byte(`{}`)}
	if err := inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, running, nil) }); err != nil {
		t.Fatal(err)
	}

	aliasID := uuid.New().String()
	if err := uc.StartSaga(ctx, cart, aliasID, testPaymentToken); err != nil {
		t.Fatalf("first alias delivery: %v", err)
	}
	if err := db.Model(&SagaTable{}).Where("id = ?", running.ID).Update("status", "COMPLETED").Error; err != nil {
		t.Fatal(err)
	}

	if err := uc.StartSaga(ctx, cart, aliasID, testPaymentToken); err != nil {
		t.Fatalf("redelivery: %v", err)
	}
	var n int64
	db.Model(&SagaTable{}).Where("cart_id = ?", cart).Count(&n)
	if n != 1 {
		t.Errorf("sagas for the cart = %d, want 1 (no new saga for the redelivered alias)", n)
	}
	if err := db.First(&SagaTable{}, "id = ?", aliasID).Error; err == nil {
		t.Error("a saga row was created under the alias id")
	}
}

// TestTimeoutMonitor_TwoReplicas_CompensateOnce runs two monitors (two pocv
// replicas) against one database at the same time: every stale saga is timed out
// and compensated exactly once, a late reply does not revive it, and the cart's
// active slot is free again.
func TestTimeoutMonitor_TwoReplicas_CompensateOnce(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	repo := NewSagaRepository(db)
	uc := usecase.NewSagaUseCase(repo, NewTransactionManager(db), nil)
	ctx := context.Background()
	now := time.Now().UTC()

	const sagas = 8
	carts := map[string]string{}
	for i := 0; i < sagas; i++ {
		id := uuid.New().String()
		carts[id] = uuid.New().String()
		if err := db.Create(&SagaTable{ID: id, CartID: carts[id], CurrentStep: "PAYMENT", Status: "IN_PROGRESS", Payload: []byte(`{}`), CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour)}).Error; err != nil {
			t.Fatal(err)
		}
	}

	clock := func() time.Time { return now }
	var total atomic.Int64
	start := make(chan struct{})
	var wg sync.WaitGroup
	for replica := 0; replica < 2; replica++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := usecase.NewTimeoutMonitor(repo, NewTransactionManager(db), 5*time.Minute, time.Second, clock)
			<-start
			n, err := m.Tick(ctx)
			if err != nil {
				t.Errorf("tick: %v", err)
			}
			total.Add(int64(n))
		}()
	}
	close(start)
	wg.Wait()
	if total.Load() < sagas {
		t.Fatalf("timed out %d sagas in total, want at least %d", total.Load(), sagas)
	}

	for id, cart := range carts {
		var saga SagaTable
		if err := db.First(&saga, "id = ?", id).Error; err != nil || saga.Status != "TIMED_OUT" {
			t.Fatalf("saga %s = %+v, %v; want TIMED_OUT", id, saga, err)
		}
		var releases int64
		db.Model(&OutboxTable{}).Where("topic = ? AND payload->>'sagaId' = ?", "cmd.inventory.resource.release", id).Count(&releases)
		var changes int64
		db.Model(&OutboxTable{}).Where("topic = ? AND payload->>'sagaId' = ? AND payload->>'status' = 'TIMED_OUT'", "evt.order.saga.status.changed", id).Count(&changes)
		if releases != 1 || changes != 1 {
			t.Errorf("saga %s: release commands = %d, status events = %d; want 1 and 1", id, releases, changes)
		}

		// A late reply is ignored.
		if err := uc.HandleOrderCreated(ctx, id, uuid.New().String()); err != nil {
			t.Fatal(err)
		}
		if err := db.First(&saga, "id = ?", id).Error; err != nil || saga.Status != "TIMED_OUT" || saga.OrderID != nil {
			t.Errorf("late reply changed saga %s: %+v, %v", id, saga, err)
		}

		// The cart is free for a new checkout.
		fresh := &domain.SagaInstance{ID: uuid.New().String(), CartID: cart, Status: domain.SagaStatusInProgress, CurrentStep: domain.StepInventory, Payload: []byte(`{}`)}
		if err := inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, fresh, nil) }); err != nil {
			t.Errorf("cart %s still blocked by the timed-out saga: %v", cart, err)
		}
	}
}

// TestTimeoutMonitor_TwoReplicas_CompensatingResendOncePerTick runs two monitors
// against one database at the same time over COMPENSATING sagas: each saga with
// attempts left gets exactly one release re-send per tick (attempts bumped,
// updated_at moved so a second tick at the same time does nothing), and each
// saga at the limit becomes FAILED with exactly one status event, freeing its
// cart. A late released reply after FAILED is ignored.
func TestTimeoutMonitor_TwoReplicas_CompensatingResendOncePerTick(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	repo := NewSagaRepository(db)
	uc := usecase.NewSagaUseCase(repo, NewTransactionManager(db), nil)
	ctx := context.Background()
	now := time.Now().UTC()
	const limit = 3

	resend, exhausted := map[string]string{}, map[string]string{}
	for i := 0; i < 8; i++ {
		id, cart := uuid.New().String(), uuid.New().String()
		attempts, set := 1, resend
		if i%2 == 1 {
			attempts, set = limit, exhausted
		}
		set[id] = cart
		if err := db.Create(&SagaTable{ID: id, CartID: cart, CurrentStep: "PAYMENT", Status: "COMPENSATING", CompensationAttempts: attempts, Payload: []byte(`{}`), CreatedAt: now.Add(-time.Hour), UpdatedAt: now.Add(-time.Hour)}).Error; err != nil {
			t.Fatal(err)
		}
	}

	tick := func(at time.Time) int64 {
		clock := func() time.Time { return at }
		var total atomic.Int64
		start := make(chan struct{})
		var wg sync.WaitGroup
		for replica := 0; replica < 2; replica++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				m := usecase.NewTimeoutMonitor(repo, NewTransactionManager(db), 5*time.Minute, time.Second, clock, usecase.WithCompensationMaxAttempts(limit))
				<-start
				n, err := m.Tick(ctx)
				if err != nil {
					t.Errorf("tick: %v", err)
				}
				total.Add(int64(n))
			}()
		}
		close(start)
		wg.Wait()
		return total.Load()
	}
	count := func(topic, id, status string) int64 {
		var n int64
		q := db.Model(&OutboxTable{}).Where("topic = ? AND payload->>'sagaId' = ?", topic, id)
		if status != "" {
			q = q.Where("payload->>'status' = ?", status)
		}
		q.Count(&n)
		return n
	}

	if got := tick(now); got != 8 {
		t.Fatalf("first tick acted on %d sagas, want exactly 8 (one per saga)", got)
	}
	// The same instant again: every saga was just touched, so nothing is stale.
	if got := tick(now); got != 0 {
		t.Fatalf("second tick at the same time acted on %d sagas, want 0", got)
	}

	for id := range resend {
		var saga SagaTable
		if err := db.First(&saga, "id = ?", id).Error; err != nil || saga.Status != "COMPENSATING" || saga.CompensationAttempts != 2 || !saga.UpdatedAt.After(now.Add(-time.Minute)) {
			t.Fatalf("saga %s = %+v, %v; want COMPENSATING, attempts 2, updated_at bumped", id, saga, err)
		}
		if n := count("cmd.inventory.resource.release", id, ""); n != 1 {
			t.Errorf("saga %s: release re-sends = %d, want exactly 1", id, n)
		}
		if n := count("evt.order.saga.status.changed", id, ""); n != 0 {
			t.Errorf("saga %s: status events = %d, want none while retrying", id, n)
		}
	}
	for id, cart := range exhausted {
		var saga SagaTable
		if err := db.First(&saga, "id = ?", id).Error; err != nil || saga.Status != "FAILED" {
			t.Fatalf("saga %s = %+v, %v; want FAILED", id, saga, err)
		}
		if n := count("cmd.inventory.resource.release", id, ""); n != 0 {
			t.Errorf("saga %s: release commands = %d, want none once the limit is reached", id, n)
		}
		if n := count("evt.order.saga.status.changed", id, "FAILED"); n != 1 {
			t.Errorf("saga %s: FAILED status events = %d, want 1", id, n)
		}
		// A late released reply after FAILED is ignored.
		if err := uc.HandleInventoryReleased(ctx, id); err != nil {
			t.Fatal(err)
		}
		if n := count("evt.order.saga.status.changed", id, ""); n != 1 {
			t.Errorf("saga %s: late reply produced a status event (%d total)", id, n)
		}
		fresh := &domain.SagaInstance{ID: uuid.New().String(), CartID: cart, Status: domain.SagaStatusInProgress, CurrentStep: domain.StepInventory, Payload: []byte(`{}`)}
		if err := inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, fresh, nil) }); err != nil {
			t.Errorf("cart %s still blocked by the failed saga: %v", cart, err)
		}
	}

	// After another full timeout (the stored updated_at ages by 6 minutes; the repository
	// stamps updated_at itself, so the clock is not moved) the re-send happens again.
	if err := db.Exec("UPDATE saga_instances SET updated_at = updated_at - interval '6 minutes' WHERE status = 'COMPENSATING'").Error; err != nil {
		t.Fatal(err)
	}
	if got := tick(time.Now().UTC()); got != int64(len(resend)) {
		t.Fatalf("third tick acted on %d sagas, want %d", got, len(resend))
	}
	for id := range resend {
		var saga SagaTable
		if err := db.First(&saga, "id = ?", id).Error; err != nil || saga.Status != "COMPENSATING" || saga.CompensationAttempts != 3 {
			t.Fatalf("saga %s = %+v, %v; want attempts 3", id, saga, err)
		}
		if n := count("cmd.inventory.resource.release", id, ""); n != 2 {
			t.Errorf("saga %s: release re-sends = %d, want 2", id, n)
		}
	}
}

// TestStartSagaFromQuote_RedeliveredEventStartsOneSaga: evt.quote.accepted is at-least-once, so
// the same event arrives again, also after the saga it started has finished; exactly one saga
// (under the quote id) and one reserve command exist, and the live cart is never fetched.
func TestStartSagaFromQuote_RedeliveredEventStartsOneSaga(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	uc := quoteUseCase(t, db, domain.CreditApproved)
	ctx := context.Background()
	q := newQuote()
	if _, err := uc.StartSagaFromQuote(ctx, q); err != nil {
		t.Fatalf("first delivery: %v", err)
	}
	if err := db.Model(&SagaTable{}).Where("id = ?", q.QuoteID).Update("status", "COMPLETED").Error; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if _, err := uc.StartSagaFromQuote(ctx, q); err != nil {
			t.Fatalf("redelivery %d: %v", i, err)
		}
	}
	var sagas, reserves int64
	db.Model(&SagaTable{}).Where("cart_id = ?", q.CartID).Count(&sagas)
	db.Model(&OutboxTable{}).Where("topic = ? AND payload->>'sagaId' = ?", "cmd.inventory.resource.reserve", q.QuoteID).Count(&reserves)
	if sagas != 1 || reserves != 1 {
		t.Errorf("sagas = %d, reserve commands = %d, want 1 and 1", sagas, reserves)
	}
}

// stubCredit answers every credit check with one decision.
type stubCredit struct{ decision string }

func (c stubCredit) Assess(context.Context, domain.CreditRequest) (domain.CreditAssessment, error) {
	return domain.CreditAssessment{Decision: c.decision, Reasons: []string{"TEST"}}, nil
}

func quoteUseCase(t *testing.T, db *gorm.DB, decision string) ports.SagaUseCase {
	t.Helper()
	return usecase.NewSagaUseCase(NewSagaRepository(db), NewTransactionManager(db), failingCartClient{t},
		usecase.WithCreditClient(stubCredit{decision}))
}

func newQuote() domain.AcceptedQuote {
	return domain.AcceptedQuote{
		QuoteID: uuid.New().String(), CartID: uuid.New().String(), CartVersion: 1, CustomerID: "cust-1",
		Items:  []domain.QuoteItem{{ID: "i1", OfferingID: "o1", Quantity: 1, UnitAmount: 10, Currency: "EUR"}},
		Totals: domain.QuoteTotals{Net: 10, Tax: 2, Gross: 12, TaxRate: 0.2, Currency: "EUR"},
	}
}

func countReserves(db *gorm.DB, sagaID string) (n int64) {
	db.Model(&OutboxTable{}).Where("topic = ? AND payload->>'sagaId' = ?", "cmd.inventory.resource.reserve", sagaID).Count(&n)
	return n
}

// TestStartSagaFromQuote_ConcurrentDeliveriesRaceOnThePrimaryKey: two consumers (or a redelivery
// racing the original) handle the same quote at once. Both pass the "no saga yet" lookup, so the
// saga's primary key (the quote id) decides: exactly one saga and one reserve command exist, the
// losers either see the winner or return an error, and the retry of such a loser is a no-op.
func TestStartSagaFromQuote_ConcurrentDeliveriesRaceOnThePrimaryKey(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	uc := quoteUseCase(t, db, domain.CreditApproved)
	ctx := context.Background()
	const workers, iterations = 16, 5
	for i := 0; i < iterations; i++ {
		q := newQuote()
		var ready, wg sync.WaitGroup
		start := make(chan struct{})
		errs := make([]error, workers)
		ready.Add(workers)
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			go func() {
				defer wg.Done()
				ready.Done()
				<-start
				_, errs[w] = uc.StartSagaFromQuote(ctx, q)
			}()
		}
		ready.Wait()
		close(start)
		wg.Wait()

		for w, err := range errs {
			if err == nil {
				continue
			}
			if _, retry := uc.StartSagaFromQuote(ctx, q); retry != nil {
				t.Fatalf("iteration %d worker %d: retry of the loser (first error %v) = %v, want a no-op", i, w, err, retry)
			}
		}
		var sagas int64
		db.Model(&SagaTable{}).Where("id = ? OR cart_id = ?", q.QuoteID, q.CartID).Count(&sagas)
		if sagas != 1 || countReserves(db, q.QuoteID) != 1 {
			t.Fatalf("iteration %d: sagas = %d, reserve commands = %d, want 1 and 1", i, sagas, countReserves(db, q.QuoteID))
		}
	}
}

// TestStartSagaFromQuote_DeclinedCreditEndsFailedWithoutSideEffects: the refusal is a visible
// FAILED saga with its reason, no reserve command, and a redelivery changes nothing.
func TestStartSagaFromQuote_DeclinedCreditEndsFailedWithoutSideEffects(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	ctx := context.Background()
	q := newQuote()
	uc := quoteUseCase(t, db, domain.CreditDeclined)
	for i := 0; i < 2; i++ {
		if _, err := uc.StartSagaFromQuote(ctx, q); err != nil {
			t.Fatalf("delivery %d: %v", i, err)
		}
	}
	var saga SagaTable
	if err := db.First(&saga, "id = ?", q.QuoteID).Error; err != nil || saga.Status != "FAILED" || saga.CurrentStep != "INIT" {
		t.Fatalf("saga = %+v, %v", saga, err)
	}
	if !strings.Contains(string(saga.History), "CREDIT_DECLINED") || !strings.Contains(string(saga.History), "TEST") {
		t.Errorf("history = %s", saga.History)
	}
	var events int64
	db.Model(&OutboxTable{}).Where("payload->>'sagaId' = ?", q.QuoteID).Count(&events)
	if countReserves(db, q.QuoteID) != 0 || events != 1 {
		t.Errorf("reserve commands = %d, events for the saga = %d, want 0 and 1 (the status event)", countReserves(db, q.QuoteID), events)
	}
	// The cart is not held by the refusal: an approved quote for it can still start.
	q2 := q
	q2.QuoteID = uuid.New().String()
	if _, err := quoteUseCase(t, db, domain.CreditApproved).StartSagaFromQuote(ctx, q2); err != nil {
		t.Fatal(err)
	}
	if countReserves(db, q2.QuoteID) != 1 {
		t.Error("a later approved quote for the same cart did not start")
	}
}

// TestStartSagaFromQuote_CartConflicts runs the cart rules against the real repository: a
// COMPLETED saga makes the cart refuse a second order (GetActiveByCartID alone would not), a
// running saga is aliased only when it is the quote's snapshot.
func TestStartSagaFromQuote_CartConflicts(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	ctx := context.Background()
	uc := quoteUseCase(t, db, domain.CreditApproved)

	t.Run("cart already checked out", func(t *testing.T) {
		first := newQuote()
		if _, err := uc.StartSagaFromQuote(ctx, first); err != nil {
			t.Fatal(err)
		}
		db.Model(&SagaTable{}).Where("id = ?", first.QuoteID).Update("status", "COMPLETED")
		second := first
		second.QuoteID = uuid.New().String()
		if _, err := uc.StartSagaFromQuote(ctx, second); err != nil {
			t.Fatal(err)
		}
		var saga SagaTable
		if err := db.First(&saga, "id = ?", second.QuoteID).Error; err != nil || saga.Status != "FAILED" || !strings.Contains(string(saga.History), "CART_ALREADY_ORDERED") {
			t.Errorf("saga = %+v, %v", saga, err)
		}
		if countReserves(db, second.QuoteID) != 0 {
			t.Error("a second order was started for a checked-out cart")
		}
	})

	t.Run("running saga: alias only on a match", func(t *testing.T) {
		running := newQuote()
		if _, err := uc.StartSagaFromQuote(ctx, running); err != nil {
			t.Fatal(err)
		}
		same := running
		same.QuoteID = uuid.New().String()
		other := running
		other.QuoteID = uuid.New().String()
		other.CartVersion = 2
		for _, q := range []domain.AcceptedQuote{same, other} {
			if _, err := uc.StartSagaFromQuote(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := NewSagaRepository(db).GetByAlias(ctx, same.QuoteID); err != nil || got == nil || got.ID != running.QuoteID {
			t.Errorf("matching quote alias = %v, %v", got, err)
		}
		var saga SagaTable
		if err := db.First(&saga, "id = ?", other.QuoteID).Error; err != nil || saga.Status != "FAILED" || !strings.Contains(string(saga.History), "CART_SAGA_MISMATCH") {
			t.Errorf("mismatching quote saga = %+v, %v", saga, err)
		}
		if got, _ := NewSagaRepository(db).GetByAlias(ctx, other.QuoteID); got != nil {
			t.Error("mismatching quote was aliased")
		}
	})
}
