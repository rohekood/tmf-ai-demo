package repository

import (
	"context"
	"sync"
	"testing"
	"time"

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
