package worker

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/adapter/repository"
	"tmf/services/pocv/internal/core/domain"
	"tmf/services/pocv/internal/usecase"

	"github.com/google/uuid"
)

// A saga that times out in PAYMENT with its authorize still unpublished: the TimeoutMonitor
// stores the release, the payment void and the status event together with the TIMED_OUT
// transition, and the outbox worker then publishes those (compensations are never stale) while
// the stale guard skips the outstanding authorize. Real Postgres, real repository, monitor and
// worker; only the broker is a recorder.
func TestTimeoutMonitor_PaymentTimeoutVoidIsQueuedAndPublishedAtomically(t *testing.T) {
	db := startPostgres(t)
	repo := repository.NewSagaRepository(db)
	tm := repository.NewTransactionManager(db)

	sagaID := uuid.New().String()
	old := time.Now().UTC().Add(-time.Hour)
	saga := &domain.SagaInstance{
		ID: sagaID, CartID: uuid.New().String(), UserID: "user-1",
		CurrentStep: domain.StepPayment, Status: domain.SagaStatusPending,
		Payload: json.RawMessage(`{}`), History: json.RawMessage(`[]`),
		CreatedAt: old, UpdatedAt: old,
	}
	authPayload, _ := json.Marshal(map[string]any{"sagaId": sagaID})
	authorize := domain.OutboxEvent{
		ID: uuid.New().String(), Topic: rabbitmq.CmdPaymentTransactionAuthorize,
		Payload: authPayload, Headers: []byte(`{}`), Status: repository.StatusPending, CreatedAt: old,
	}
	if err := tm.Run(context.Background(), func(ctx context.Context) error {
		return repo.Create(ctx, saga, []domain.OutboxEvent{authorize})
	}); err != nil {
		t.Fatal(err)
	}

	monitor := usecase.NewTimeoutMonitor(repo, tm, time.Minute, time.Minute, time.Now)
	if n, err := monitor.Tick(context.Background()); err != nil || n != 1 {
		t.Fatalf("Tick = %d, %v; want 1 saga timed out", n, err)
	}

	var got repository.SagaTable
	if err := db.First(&got, "id = ?", sagaID).Error; err != nil {
		t.Fatal(err)
	}
	if got.Status != string(domain.SagaStatusTimedOut) {
		t.Fatalf("saga status = %s, want TIMED_OUT", got.Status)
	}
	// Queued in the same transaction as the transition: all three rows exist, still pending.
	var pending []repository.OutboxEventModel
	if err := db.Where("status = ? AND topic <> ?", repository.StatusPending, rabbitmq.CmdPaymentTransactionAuthorize).
		Find(&pending).Error; err != nil {
		t.Fatal(err)
	}
	queued := map[string]bool{}
	for _, e := range pending {
		queued[e.Topic] = true
		if e.Topic == rabbitmq.CmdPaymentVoid {
			var body map[string]any
			_ = json.Unmarshal(e.Payload, &body)
			// The literal is deliberate: this test lives outside package usecase and pins the wire
			// value of compensationReasonSagaTimedOut (docs/interfaces/billing.json).
			if body["sagaId"] != sagaID || body["reason"] != "SagaTimedOut" {
				t.Errorf("void payload = %v, want sagaId %s and reason SagaTimedOut", body, sagaID)
			}
		}
	}
	if !queued[rabbitmq.CmdInventoryResourceRelease] || !queued[rabbitmq.CmdPaymentVoid] || len(pending) != 3 {
		t.Fatalf("queued after timeout = %v (%d rows), want release, void and the status event", queued, len(pending))
	}

	published := relay(db)
	joined := strings.Join(published, ",")
	if !strings.Contains(joined, rabbitmq.CmdPaymentVoid) || !strings.Contains(joined, rabbitmq.CmdInventoryResourceRelease) {
		t.Errorf("published %v, want the release and the void", published)
	}
	if strings.Contains(joined, rabbitmq.CmdPaymentTransactionAuthorize) {
		t.Errorf("published %v: the outstanding authorize must be skipped as stale", published)
	}
	if s := statusOf(t, db, uuid.MustParse(authorize.ID)); s != repository.StatusSkippedStale {
		t.Errorf("authorize = %s, want SKIPPED_STALE", s)
	}
}
