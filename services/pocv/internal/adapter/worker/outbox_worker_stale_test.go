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

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func seedSaga(t *testing.T, db *gorm.DB, status domain.SagaStatus, step domain.SagaStep) string {
	t.Helper()
	id := uuid.New().String()
	err := db.Create(&repository.SagaTable{
		ID: id, CartID: uuid.New().String(), CurrentStep: string(step), Status: string(status),
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}).Error
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// seedCommand stores a due row: attempts 0 is a first attempt, attempts > 0 a FAILED retry whose
// time has come (a pre-migration FAILED row is attempts 0 with status FAILED).
func seedCommand(t *testing.T, db *gorm.DB, topic, sagaID, status string, attempts int) uuid.UUID {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"sagaId": sagaID})
	past := time.Now().UTC().Add(-time.Minute)
	e := repository.OutboxEventModel{
		ID: uuid.New(), Topic: topic, Payload: payload, Status: status, Attempts: attempts,
		CreatedAt: time.Now().UTC().Add(-time.Hour),
	}
	if status == repository.StatusFailed {
		e.NextAttemptAt = &past
	}
	if err := db.Create(&e).Error; err != nil {
		t.Fatal(err)
	}
	return e.ID
}

func relay(db *gorm.DB) []string {
	var published []string
	NewOutboxWorker(db, topicsOf(&published), "ex").processBatch(context.Background())
	return published
}

// A retried command whose saga timed out meanwhile (the retry backoff outlasted the saga timeout)
// must not reach the provider; the compensating release queued by the timeout still goes out.
func TestOutboxWorker_StaleRetriedCommandNotPublishedAfterTimeout(t *testing.T) {
	db := startPostgres(t)
	saga := seedSaga(t, db, domain.SagaStatusTimedOut, domain.StepInventory)
	reserve := seedCommand(t, db, rabbitmq.CmdInventoryResourceReserve, saga, repository.StatusFailed, 3)
	release := seedCommand(t, db, rabbitmq.CmdInventoryResourceRelease, saga, repository.StatusPending, 0)

	published := relay(db)

	if strings.Join(published, ",") != rabbitmq.CmdInventoryResourceRelease {
		t.Errorf("published %v, want only the release", published)
	}
	got := load(t, db, reserve)
	if got.Status != repository.StatusSkippedStale || got.NextAttemptAt != nil || got.ProcessedAt != nil {
		t.Errorf("stale reserve = %s next=%v processed=%v, want SKIPPED_STALE, no retry, not processed", got.Status, got.NextAttemptAt, got.ProcessedAt)
	}
	if s := statusOf(t, db, release); s != repository.StatusPublished {
		t.Errorf("release = %s, want PUBLISHED", s)
	}
	if again := relay(db); len(again) != 0 {
		t.Errorf("a skipped row was polled again: %v", again)
	}
}

// A row that was FAILED before migration 000010 (attempts 0, no retry time) for a saga that is
// already terminal is not replayed by the first poll after the migration.
func TestOutboxWorker_PreMigrationFailedRowForTerminalSagaNotReplayed(t *testing.T) {
	db := startPostgres(t)
	for _, tc := range []struct {
		status domain.SagaStatus
		step   domain.SagaStep
		topic  string
	}{
		{domain.SagaStatusFailed, domain.StepPayment, rabbitmq.CmdPaymentTransactionAuthorize},
		{domain.SagaStatusCompleted, domain.StepOrderCreation, rabbitmq.CmdOrderManagementCreate},
		{domain.SagaStatusCompensating, domain.StepPayment, rabbitmq.CmdPaymentTransactionAuthorize},
		{domain.SagaStatusInProgress, domain.StepPayment, rabbitmq.CmdInventoryResourceReserve}, // moved on to another step
	} {
		id := seedCommand(t, db, tc.topic, seedSaga(t, db, tc.status, tc.step), repository.StatusFailed, 0)
		if published := relay(db); len(published) != 0 {
			t.Errorf("saga %s/%s: replayed %v", tc.status, tc.step, published)
		}
		if s := statusOf(t, db, id); s != repository.StatusSkippedStale {
			t.Errorf("saga %s/%s: row = %s, want SKIPPED_STALE", tc.status, tc.step, s)
		}
	}
}

// A first-attempt command can be stale too (worker down longer than the saga timeout).
func TestOutboxWorker_StaleFirstAttemptCommandNotPublished(t *testing.T) {
	db := startPostgres(t)
	id := seedCommand(t, db, rabbitmq.CmdPaymentTransactionAuthorize, seedSaga(t, db, domain.SagaStatusTimedOut, domain.StepPayment), repository.StatusPending, 0)
	if published := relay(db); len(published) != 0 {
		t.Errorf("published %v", published)
	}
	if s := statusOf(t, db, id); s != repository.StatusSkippedStale {
		t.Errorf("row = %s, want SKIPPED_STALE", s)
	}
}

// Commands whose saga is still waiting in the issuing step are published, retried or not.
// Compensation commands and events always are, whatever the saga state.
func TestOutboxWorker_ValidAndNonStepRowsStillPublished(t *testing.T) {
	db := startPostgres(t)
	live := seedSaga(t, db, domain.SagaStatusInProgress, domain.StepInventory)
	dead := seedSaga(t, db, domain.SagaStatusFailed, domain.StepPayment)
	ids := []uuid.UUID{
		seedCommand(t, db, rabbitmq.CmdInventoryResourceReserve, live, repository.StatusFailed, 2),
		seedCommand(t, db, rabbitmq.CmdInventoryResourceReserve, live, repository.StatusPending, 0),
		seedCommand(t, db, rabbitmq.CmdInventoryResourceRelease, dead, repository.StatusFailed, 4),
		seedCommand(t, db, rabbitmq.EvtOrderSagaStatusChanged, dead, repository.StatusFailed, 1),
		// Unknown saga, no sagaId, bad sagaId: no evidence of staleness, so published.
		seedCommand(t, db, rabbitmq.CmdOrderManagementCreate, uuid.New().String(), repository.StatusPending, 0),
		seedCommand(t, db, rabbitmq.CmdOrderManagementCreate, "", repository.StatusPending, 0),
		seedCommand(t, db, rabbitmq.CmdOrderManagementCreate, "not-a-uuid", repository.StatusPending, 0),
	}
	bad := repository.OutboxEventModel{ID: uuid.New(), Topic: rabbitmq.CmdOrderManagementCreate, Payload: []byte(`[]`),
		Status: repository.StatusPending, CreatedAt: time.Now().UTC().Add(-time.Hour)}
	if err := db.Create(&bad).Error; err != nil {
		t.Fatal(err)
	}
	ids = append(ids, bad.ID)

	if published := relay(db); len(published) != len(ids) {
		t.Errorf("published %v, want all %d rows", published, len(ids))
	}
	for _, id := range ids {
		if s := statusOf(t, db, id); s != repository.StatusPublished {
			t.Errorf("row %s = %s, want PUBLISHED", id, s)
		}
	}
}

// The guard reads the saga in the claim transaction: when that read fails the batch aborts and
// the row stays claimable.
func TestOutboxWorker_SagaLookupErrorAbortsBatch(t *testing.T) {
	db := startPostgres(t)
	id := seedCommand(t, db, rabbitmq.CmdInventoryResourceReserve, uuid.New().String(), repository.StatusPending, 0)
	if err := db.Exec("ALTER TABLE saga_instances RENAME COLUMN current_step TO current_step_x").Error; err != nil {
		t.Fatal(err)
	}
	if published := relay(db); len(published) != 0 {
		t.Errorf("published %v", published)
	}
	if s := statusOf(t, db, id); s != repository.StatusPending {
		t.Errorf("row = %s, want PENDING", s)
	}
}

// Each step command is published only while its saga is waiting (PENDING or IN_PROGRESS, the
// two domain.PendingStatuses that SagaStatus.IsPending accepts) in the step that issues it
// (reserve: INVENTORY, authorize: PAYMENT, order create: ORDER_CREATION, order hold: ORDER_HOLD) and skipped as
// SKIPPED_STALE in every other step, and in every step once the saga is terminal, TIMED_OUT or
// COMPENSATING. This pins every issuingStep entry and both waiting statuses. The current
// lifecycle creates sagas IN_PROGRESS, but PENDING is a waiting state the domain, the timeout
// monitor and its index all recognise, so the guard must treat it the same.
func TestOutboxWorker_StepCommandPublishedOnlyInIssuingStep(t *testing.T) {
	db := startPostgres(t)
	steps := []domain.SagaStep{domain.StepInit, domain.StepInventory, domain.StepPayment, domain.StepOrderCreation, domain.StepOrderHold}
	statuses := []domain.SagaStatus{
		domain.SagaStatusPending, domain.SagaStatusInProgress,
		domain.SagaStatusCompleted, domain.SagaStatusFailed, domain.SagaStatusTimedOut, domain.SagaStatusCompensating, domain.SagaStatusHeld,
	}
	for _, tc := range []struct {
		topic string
		step  domain.SagaStep
	}{
		{rabbitmq.CmdInventoryResourceReserve, domain.StepInventory},
		{rabbitmq.CmdPaymentTransactionAuthorize, domain.StepPayment},
		{rabbitmq.CmdOrderManagementCreate, domain.StepOrderCreation},
		{rabbitmq.CmdOrderManagementHold, domain.StepOrderHold},
	} {
		for _, status := range statuses {
			for _, current := range steps {
				id := seedCommand(t, db, tc.topic, seedSaga(t, db, status, current), repository.StatusPending, 0)
				published := relay(db)
				want, wantPublished := repository.StatusSkippedStale, 0
				if (status == domain.SagaStatusPending || status == domain.SagaStatusInProgress) && current == tc.step {
					want, wantPublished = repository.StatusPublished, 1
				}
				if len(published) != wantPublished {
					t.Errorf("%s with saga %s at %s: published %v, want %d", tc.topic, status, current, published, wantPublished)
				}
				if s := statusOf(t, db, id); s != want {
					t.Errorf("%s with saga %s at %s: row = %s, want %s", tc.topic, status, current, s, want)
				}
			}
		}
	}
}

// The compensation commands are issued for a saga that is no longer in a forward step (the
// timeout queues the release for a TIMED_OUT one, a late order or payment reply queues the cancel
// or void for a TIMED_OUT one), so the guard must publish them whatever the saga's status and
// step, on first attempts and retries alike. Skipping one would leave the side effect in place.
func TestOutboxWorker_CompensationCommandsNeverSkipped(t *testing.T) {
	db := startPostgres(t)
	topics := []string{rabbitmq.CmdInventoryResourceRelease, rabbitmq.CmdOrderManagementCancel, rabbitmq.CmdPaymentVoid}
	steps := []domain.SagaStep{domain.StepInit, domain.StepInventory, domain.StepPayment, domain.StepOrderCreation}
	statuses := []domain.SagaStatus{
		domain.SagaStatusPending, domain.SagaStatusInProgress,
		domain.SagaStatusCompleted, domain.SagaStatusFailed, domain.SagaStatusTimedOut, domain.SagaStatusCompensating,
	}
	for _, topic := range topics {
		for _, status := range statuses {
			for _, step := range steps {
				for _, row := range []struct {
					status   string
					attempts int
				}{{repository.StatusPending, 0}, {repository.StatusFailed, 3}} {
					id := seedCommand(t, db, topic, seedSaga(t, db, status, step), row.status, row.attempts)
					published := relay(db)
					if len(published) != 1 || published[0] != topic {
						t.Errorf("%s with saga %s at %s (%s): published %v", topic, status, step, row.status, published)
					}
					if s := statusOf(t, db, id); s != repository.StatusPublished {
						t.Errorf("%s with saga %s at %s (%s): row = %s, want PUBLISHED", topic, status, step, row.status, s)
					}
				}
			}
		}
	}
}

// The never-guarded set and the guarded step commands never overlap, and every command the saga
// queues is in exactly one of them, so a new saga command must be classified on purpose.
func TestCompensationCommandsAreDisjointFromGuardedStepCommands(t *testing.T) {
	for topic := range compensationCommands {
		if _, guarded := issuingStep[topic]; guarded {
			t.Errorf("%s is both a compensation command and a guarded step command", topic)
		}
	}
	for _, topic := range []string{
		rabbitmq.CmdInventoryResourceRelease, rabbitmq.CmdOrderManagementCancel, rabbitmq.CmdPaymentVoid,
	} {
		if !compensationCommands[topic] {
			t.Errorf("%s must be in compensationCommands", topic)
		}
	}
	for _, topic := range []string{
		rabbitmq.CmdInventoryResourceReserve, rabbitmq.CmdPaymentTransactionAuthorize, rabbitmq.CmdOrderManagementCreate, rabbitmq.CmdOrderManagementHold,
	} {
		if _, ok := issuingStep[topic]; !ok {
			t.Errorf("%s must be a guarded step command", topic)
		}
	}
}

// The never-guarded set wins even over a (mistaken) issuingStep entry for the same topic.
func TestOutboxWorker_CompensationSetOverridesIssuingStep(t *testing.T) {
	db := startPostgres(t)
	issuingStep[rabbitmq.CmdPaymentVoid] = domain.StepPayment
	t.Cleanup(func() { delete(issuingStep, rabbitmq.CmdPaymentVoid) })

	id := seedCommand(t, db, rabbitmq.CmdPaymentVoid, seedSaga(t, db, domain.SagaStatusTimedOut, domain.StepOrderCreation), repository.StatusPending, 0)
	if published := relay(db); len(published) != 1 {
		t.Errorf("published %v, want the void", published)
	}
	if s := statusOf(t, db, id); s != repository.StatusPublished {
		t.Errorf("row = %s, want PUBLISHED", s)
	}
}
