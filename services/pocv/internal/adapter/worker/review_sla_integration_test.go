package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/adapter/repository"
	"tmf/services/pocv/internal/core/domain"
	"tmf/services/pocv/internal/usecase"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The credit referral review SLA against real Postgres (gap-025-credit-referral-review-sla; this
// stands in for a compose smoke, which other tasks running in parallel make impractical): a saga
// is held by the real HandleOrderHeld, two monitors replicas (real repository, real row lock) run
// the SLA concurrently at the reminder time and again at the expiry time, the outbox relay
// publishes what was queued, and Order Management's answer (simulated: it is another service)
// is handled by the real HandleOrderReviewed.

// reviewHeldAt is when the saga is held: a Tuesday, so the weekday rule never depends on the day
// the test runs (the unit tests pin that rule).
var reviewHeldAt = time.Date(2026, 3, 3, 10, 0, 0, 0, time.UTC)

// offsetClock is the monitors' clock: reviewHeldAt plus an offset the test moves forward.
type offsetClock struct {
	mu     sync.Mutex
	offset time.Duration
}

func (c *offsetClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return reviewHeldAt.Add(c.offset)
}

func (c *offsetClock) advance(d time.Duration) {
	c.mu.Lock()
	c.offset += d
	c.mu.Unlock()
}

// heldReferredSaga starts a saga at ORDER_HOLD and lets the real use case hold it.
func heldReferredSaga(t *testing.T, db *gorm.DB, uc interface {
	HandleOrderHeld(context.Context, string, string) error
}) (sagaID, orderID, cartID string) {
	t.Helper()
	sagaID, orderID, cartID = uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now().UTC()
	if err := db.Create(&repository.SagaTable{
		ID: sagaID, CartID: cartID, CurrentStep: string(domain.StepOrderHold), Status: string(domain.SagaStatusInProgress),
		Payload: []byte(`{"customerId":"cust-1","creditReferral":{"reasons":["ARREARS"]}}`), History: []byte(`[]`),
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := uc.HandleOrderHeld(context.Background(), sagaID, orderID); err != nil {
		t.Fatal(err)
	}
	// Move the hold to reviewHeldAt (the real use case stamped the real time).
	history, _ := json.Marshal([]map[string]any{{"at": reviewHeldAt, "event": domain.HistoryCreditReviewHeld, "orderId": orderID}})
	if err := db.Model(&repository.SagaTable{}).Where("id = ?", sagaID).UpdateColumn("history", history).Error; err != nil {
		t.Fatal(err)
	}
	return sagaID, orderID, cartID
}

func reviewCommands(t *testing.T, db *gorm.DB, status string) []map[string]any {
	t.Helper()
	var rows []repository.OutboxEventModel
	if err := db.Where("topic = ? AND status = ?", rabbitmq.CmdOrderManagementReview, status).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, r := range rows {
		var body map[string]any
		_ = json.Unmarshal(r.Payload, &body)
		out = append(out, body)
	}
	return out
}

func sagaRow(t *testing.T, db *gorm.DB, id string) repository.SagaTable {
	t.Helper()
	var s repository.SagaTable
	if err := db.First(&s, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	return s
}

// runBoth runs ReviewTick on two monitors at once and sums what they did.
func runBoth(t *testing.T, a, b *usecase.TimeoutMonitor) (reminded, expired int) {
	t.Helper()
	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, m := range []*usecase.TimeoutMonitor{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, e, err := m.ReviewTick(context.Background())
			if err != nil {
				t.Errorf("ReviewTick: %v", err)
			}
			mu.Lock()
			reminded, expired = reminded+r, expired+e
			mu.Unlock()
		}()
	}
	wg.Wait()
	return reminded, expired
}

func TestReviewSLA_RemindThenExpireAgainstPostgres(t *testing.T) {
	db := startPostgres(t)
	repo := repository.NewSagaRepository(db)
	tm := repository.NewTransactionManager(db)
	uc := usecase.NewSagaUseCase(repo, tm, nil)
	clock := &offsetClock{}
	// Working hours 00:00-23:59 in UTC make 4 working hours about 4 hours on a Tuesday.
	sla, err := usecase.NewReviewSLA(4*time.Hour, 72*time.Hour, "UTC", "00:00", "23:59")
	if err != nil {
		t.Fatal(err)
	}
	newMonitor := func() *usecase.TimeoutMonitor {
		return usecase.NewTimeoutMonitor(repo, tm, 5*time.Minute, time.Minute, clock.Now, usecase.WithReviewSLA(sla))
	}
	a, b := newMonitor(), newMonitor()

	sagaID, orderID, cartID := heldReferredSaga(t, db, uc)

	// Nothing is due right after the hold.
	if r, e := runBoth(t, a, b); r != 0 || e != 0 {
		t.Fatalf("right after the hold: %d reminders, %d expiries", r, e)
	}

	// Past the reminder: exactly one of the two replicas reminds; nothing is published.
	clock.advance(5 * time.Hour)
	if r, e := runBoth(t, a, b); r != 1 || e != 0 {
		t.Fatalf("at the reminder: %d reminders, %d expiries; want 1 and 0", r, e)
	}
	if r, e := runBoth(t, a, b); r != 0 || e != 0 {
		t.Fatalf("after the reminder: %d, %d; want nothing again", r, e)
	}
	if got := reviewCommands(t, db, repository.StatusPending); len(got) != 0 {
		t.Fatalf("review commands queued by the reminder: %v", got)
	}
	if s := sagaRow(t, db, sagaID); s.Status != string(domain.SagaStatusHeld) {
		t.Fatalf("status = %s, want HELD", s.Status)
	}

	// Past the expiry: exactly one replica queues the rejection, once.
	clock.advance(70 * time.Hour)
	if r, e := runBoth(t, a, b); r != 0 || e != 1 {
		t.Fatalf("at the expiry: %d reminders, %d expiries; want 0 and 1", r, e)
	}
	if r, e := runBoth(t, a, b); r != 0 || e != 0 {
		t.Fatalf("after the expiry: %d, %d; want nothing again", r, e)
	}
	cmds := reviewCommands(t, db, repository.StatusPending)
	if len(cmds) != 1 || cmds[0]["orderId"] != orderID || cmds[0]["decision"] != "rejected" || !strings.HasPrefix(fmt.Sprint(cmds[0]["reason"]), "review expired (ref ") {
		t.Fatalf("review commands = %v, want one rejection of %s with reason 'review expired'", cmds, orderID)
	}
	if s := sagaRow(t, db, sagaID); s.Status != string(domain.SagaStatusHeld) {
		t.Fatalf("status = %s, want HELD until Order Management answers", s.Status)
	}
	expiryReason := fmt.Sprint(cmds[0]["reason"])

	// The relay publishes the command (review is not a guarded step command).
	if published := relay(db); !strings.Contains(strings.Join(published, ","), rabbitmq.CmdOrderManagementReview) {
		t.Fatalf("published %v, want cmd.order.management.review", published)
	}

	// Order Management rejects the order and answers; the saga fails as expired and frees the cart.
	if err := uc.HandleOrderReviewed(context.Background(), sagaID, orderID, "rejected", "applied", expiryReason); err != nil {
		t.Fatal(err)
	}
	s := sagaRow(t, db, sagaID)
	if s.Status != string(domain.SagaStatusFailed) || !strings.Contains(string(s.History), domain.CreditReviewExpired) {
		t.Fatalf("saga = %s %s, want FAILED with %s", s.Status, s.History, domain.CreditReviewExpired)
	}
	// The cart's single active slot is free: another saga for the cart can be created.
	now := time.Now().UTC()
	if err := db.Create(&repository.SagaTable{ID: uuid.NewString(), CartID: cartID, CurrentStep: "INIT", Status: "PENDING", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("the cart's slot is still taken: %v", err)
	}
	// A late repeat of the answer changes nothing.
	if err := uc.HandleOrderReviewed(context.Background(), sagaID, orderID, "rejected", "already_applied", expiryReason); err != nil {
		t.Fatal(err)
	}
}

// A person's decision that Order Management applied before the expiry resumes the saga; the
// monitor then leaves it alone, and the expiry's own answer (conflict) is ignored.
func TestReviewSLA_HumanApprovalBeforeExpiryWins(t *testing.T) {
	db := startPostgres(t)
	repo := repository.NewSagaRepository(db)
	tm := repository.NewTransactionManager(db)
	uc := usecase.NewSagaUseCase(repo, tm, nil)
	clock := &offsetClock{}
	sla, err := usecase.NewReviewSLA(4*time.Hour, 72*time.Hour, "UTC", "00:00", "23:59")
	if err != nil {
		t.Fatal(err)
	}
	m := usecase.NewTimeoutMonitor(repo, tm, 5*time.Minute, time.Minute, clock.Now, usecase.WithReviewSLA(sla))

	sagaID, orderID, _ := heldReferredSaga(t, db, uc)
	if err := uc.HandleOrderReviewed(context.Background(), sagaID, orderID, "approved", "applied", "ok"); err != nil {
		t.Fatal(err)
	}
	clock.advance(100 * time.Hour)
	if r, e, err := m.ReviewTick(context.Background()); err != nil || r != 0 || e != 0 {
		t.Fatalf("ReviewTick = %d, %d, %v; want nothing for a resumed saga", r, e, err)
	}
	if got := reviewCommands(t, db, repository.StatusPending); len(got) != 0 {
		t.Fatalf("review commands = %v", got)
	}
	// Had the rejection been queued first, Order Management answers it with a conflict: ignored.
	if err := uc.HandleOrderReviewed(context.Background(), sagaID, orderID, "rejected", "conflict", domain.ReviewExpiredReason); err != nil {
		t.Fatal(err)
	}
	if s := sagaRow(t, db, sagaID); s.Status != string(domain.SagaStatusInProgress) || s.CurrentStep != string(domain.StepInventory) {
		t.Fatalf("saga = %s at %s, want IN_PROGRESS at INVENTORY", s.Status, s.CurrentStep)
	}
}
