package repository

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"tmf/services/pocv/internal/core/domain"
	"tmf/services/pocv/internal/usecase"

	"github.com/google/uuid"
)

// TestSagaHandlers_ConcurrentRedelivery_EmitOneCommand redelivers the same reply
// to several consumers at once. Without a row lock every goroutine reads the saga
// still in the old step and each one emits the next command; with SELECT FOR UPDATE
// the handlers serialise and only the first one transitions the saga.
func TestSagaHandlers_ConcurrentRedelivery_EmitOneCommand(t *testing.T) {
	db := setupIntegrationDB(t)
	if db == nil {
		return
	}
	repo := NewSagaRepository(db)
	uc := usecase.NewSagaUseCase(repo, nil)
	ctx := context.Background()

	cases := []struct {
		name   string
		step   string
		handle func(string) error
		topic  string
		after  string
	}{
		{"inventory reserved", "INVENTORY", func(id string) error { return uc.HandleInventoryReserved(ctx, id) }, "cmd.payment.transaction.authorize", "PAYMENT"},
		{"payment authorized", "PAYMENT", func(id string) error { return uc.HandlePaymentAuthorized(ctx, id) }, "cmd.order.management.create", "ORDER_CREATION"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.New().String()
			now := time.Now()
			if err := db.Create(&SagaTable{ID: id, CartID: uuid.New().String(), CurrentStep: tc.step, Status: "IN_PROGRESS", Payload: []byte(`{}`), CreatedAt: now, UpdatedAt: now}).Error; err != nil {
				t.Fatal(err)
			}

			const workers = 12
			start := make(chan struct{})
			errs := make(chan error, workers)
			var wg sync.WaitGroup
			for i := 0; i < workers; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					errs <- tc.handle(id)
				}()
			}
			close(start)
			wg.Wait()
			close(errs)
			for err := range errs {
				if err != nil {
					t.Errorf("handler error: %v", err)
				}
			}

			var saga SagaTable
			if err := db.First(&saga, "id = ?", id).Error; err != nil || saga.CurrentStep != tc.after {
				t.Fatalf("saga = %+v, %v; want step %s", saga, err, tc.after)
			}
			var n int64
			// The payload is empty, so the outbox rows of this test are told apart by topic and time.
			db.Model(&OutboxTable{}).Where("topic = ? AND created_at >= ?", tc.topic, now.Add(-time.Second)).Count(&n)
			if n != 1 {
				t.Errorf("%s commands = %d, want exactly 1", tc.topic, n)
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
	if err := repo.Create(ctx, first, nil); err != nil {
		t.Fatal(err)
	}

	second := &domain.SagaInstance{ID: uuid.New().String(), CartID: cart, Status: domain.SagaStatusInProgress, CurrentStep: domain.StepInventory, Payload: []byte(`{}`)}
	if err := repo.Create(ctx, second, nil); !errors.Is(err, domain.ErrActiveSagaExists) {
		t.Errorf("second active saga for the cart: err = %v, want ErrActiveSagaExists", err)
	}

	samePK := &domain.SagaInstance{ID: first.ID, CartID: uuid.New().String(), Status: domain.SagaStatusInProgress, CurrentStep: domain.StepInventory, Payload: []byte(`{}`)}
	err := repo.Create(ctx, samePK, nil)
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
	uc := usecase.NewSagaUseCase(repo, failingCartClient{t})
	ctx := context.Background()
	cart := uuid.New().String()
	running := &domain.SagaInstance{ID: uuid.New().String(), CartID: cart, Status: domain.SagaStatusInProgress, CurrentStep: domain.StepInventory, Payload: []byte(`{}`)}
	if err := repo.Create(ctx, running, nil); err != nil {
		t.Fatal(err)
	}

	aliasID := uuid.New().String()
	if err := uc.StartSaga(ctx, cart, aliasID); err != nil {
		t.Fatalf("first alias delivery: %v", err)
	}
	if err := db.Model(&SagaTable{}).Where("id = ?", running.ID).Update("status", "COMPLETED").Error; err != nil {
		t.Fatal(err)
	}

	if err := uc.StartSaga(ctx, cart, aliasID); err != nil {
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
