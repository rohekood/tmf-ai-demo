package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
)

// The credit referral review (gap-025-credit-referral-review): a checkout whose credit check was
// referred starts at ORDER_HOLD, where Order Management stores the order held; the saga is HELD until
// an operator approves (it resumes at INVENTORY, the order exists) or rejects it (FAILED).

const (
	heldOrderID   = "0c1d2e3f-6a53-4c8e-9f55-0e0b3a8e7a22"
	cartWithItems = `{"id":"cart-1","items":[{"id":"i1","cartId":"cart-1","offeringId":"o1","quantity":1,"unitPrice":10,"unitAmount":10,"currency":"EUR","productConfig":{},"price":{"amount":10,"currency":"EUR"},"itemPrice":[{"priceType":"recurring","unitPrice":10,"currency":"EUR"}]}],"totalPriceAmount":10,"totalPriceCurrency":"EUR"}`
)

func referral(reasons ...string) domain.CreditReferral {
	return domain.CreditReferral{Reasons: reasons}
}

func decode(t *testing.T, e domain.OutboxEvent) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(e.Payload, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func topics(events []domain.OutboxEvent) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = e.Topic
	}
	return out
}

func historyEvents(t *testing.T, s *domain.SagaInstance) []map[string]any {
	t.Helper()
	var h []map[string]any
	if err := json.Unmarshal(s.History, &h); err != nil {
		t.Fatalf("history %q: %v", s.History, err)
	}
	return h
}

func TestStartReferredSaga_StartsAtOrderHoldAndAsksOrderManagementToHoldTheOrder(t *testing.T) {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "user-7")
	var saga *domain.SagaInstance
	var events []domain.OutboxEvent
	repo := &mockSagaRepository{create: func(_ context.Context, s *domain.SagaInstance, e []domain.OutboxEvent) error {
		saga, events = s, e
		return nil
	}}
	cart := &mockCartClient{getCart: func(context.Context, string) (map[string]any, error) {
		return map[string]any{"id": "cart-1", "items": []any{map[string]any{"offeringId": "o1"}}}, nil
	}}

	if err := NewSagaUseCase(repo, repo, cart).StartReferredSaga(ctx, "cart-1", "saga-1", testPaymentToken, referral("ARREARS")); err != nil {
		t.Fatal(err)
	}

	if saga.ID != "saga-1" || saga.Status != domain.SagaStatusInProgress || saga.CurrentStep != domain.StepOrderHold || saga.UserID != "user-7" {
		t.Errorf("saga = %+v, want IN_PROGRESS at ORDER_HOLD for user-7", saga)
	}
	if got := topics(events); len(got) != 2 || got[0] != rabbitmq.CmdOrderManagementHold || got[1] != rabbitmq.EvtOrderSagaStatusChanged {
		t.Fatalf("events = %v, want the hold command and the status event only (nothing reserved or charged)", got)
	}
	hold := decode(t, events[0])
	if hold["sagaId"] != "saga-1" || hold["id"] != "cart-1" || hold["items"] == nil {
		t.Errorf("hold command = %v, want the cart plus the sagaId", hold)
	}
	ref, _ := hold["creditReferral"].(map[string]any)
	if r, _ := ref["reasons"].([]any); len(r) != 1 || r[0] != "ARREARS" {
		t.Errorf("creditReferral = %v", hold["creditReferral"])
	}
	// The referral travels with the saga's cart payload: the saga query hands it to the UI.
	var payload struct {
		CreditReferral struct{ Reasons []string } `json:"creditReferral"`
	}
	if err := json.Unmarshal(saga.Payload, &payload); err != nil || len(payload.CreditReferral.Reasons) != 1 {
		t.Errorf("saga payload = %s (%v)", saga.Payload, err)
	}
	if status := decode(t, events[1]); status["status"] != "IN_PROGRESS" || status["currentStep"] != "ORDER_HOLD" {
		t.Errorf("status event = %v", status)
	}
	if h := storedHeaders(t, events[0]); h["X-User-ID"] != "user-7" {
		t.Errorf("hold headers = %v", h)
	}
}

func TestStartReferredSaga_NoReasonsIsAnEmptyList(t *testing.T) {
	var events []domain.OutboxEvent
	repo := &mockSagaRepository{create: func(_ context.Context, _ *domain.SagaInstance, e []domain.OutboxEvent) error {
		events = e
		return nil
	}}
	cart := &mockCartClient{getCart: func(context.Context, string) (map[string]any, error) { return map[string]any{}, nil }}
	if err := NewSagaUseCase(repo, repo, cart).StartReferredSaga(context.Background(), "cart-1", "saga-1", testPaymentToken, domain.CreditReferral{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(events[0].Payload), `"reasons":[]`) {
		t.Errorf("hold command = %s", events[0].Payload)
	}
}

func TestStartReferredSaga_IsIdempotentLikeAnyCheckout(t *testing.T) {
	cart := &mockCartClient{getCart: func(context.Context, string) (map[string]any, error) { return map[string]any{}, nil }}
	t.Run("a redelivered command whose saga exists is a no-op", func(t *testing.T) {
		repo := &mockSagaRepository{
			get: func(context.Context, string) (*domain.SagaInstance, error) {
				return &domain.SagaInstance{ID: "saga-1"}, nil
			},
			create: func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error {
				t.Error("created a second saga")
				return nil
			},
		}
		if err := NewSagaUseCase(repo, repo, cart).StartReferredSaga(context.Background(), "cart-1", "saga-1", testPaymentToken, referral()); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a repeat checkout folds into the cart's running (held) saga", func(t *testing.T) {
		var alias [2]string
		repo := &mockSagaRepository{
			getByCartID: func(context.Context, string) (*domain.SagaInstance, error) {
				return &domain.SagaInstance{ID: "held-saga", Status: domain.SagaStatusHeld}, nil
			},
			createAlias: func(_ context.Context, a, s string) error { alias = [2]string{a, s}; return nil },
		}
		if err := NewSagaUseCase(repo, repo, cart).StartReferredSaga(context.Background(), "cart-1", "saga-2", testPaymentToken, referral()); err != nil {
			t.Fatal(err)
		}
		if alias != [2]string{"saga-2", "held-saga"} {
			t.Errorf("alias = %v", alias)
		}
	})
	t.Run("a cart that cannot be read is retried", func(t *testing.T) {
		repo := &mockSagaRepository{}
		failing := &mockCartClient{getCart: func(context.Context, string) (map[string]any, error) { return nil, errors.New("cart down") }}
		if err := NewSagaUseCase(repo, repo, failing).StartReferredSaga(context.Background(), "cart-1", "saga-1", testPaymentToken, referral()); err == nil {
			t.Error("error swallowed")
		}
	})
}

func TestStartSagaFromQuote_AReferredCustomerGetsAHeldOrderNotARefusal(t *testing.T) {
	ctx := context.Background()
	repo := newRejectionRepo()
	credit := &mockCreditClient{decision: domain.CreditReferred, reasons: []string{"ARREARS_LIMIT_EXCEEDED"}}

	res, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(credit)).StartSagaFromQuote(ctx, quoteFixture())

	if err != nil || res.Outcome != domain.QuoteHandoverStarted {
		t.Fatalf("res = %+v, err = %v, want started", res, err)
	}
	if repo.saga.ID != "quote-1" || repo.saga.Status != domain.SagaStatusInProgress || repo.saga.CurrentStep != domain.StepOrderHold {
		t.Errorf("saga = %+v, want IN_PROGRESS at ORDER_HOLD under the quote id", repo.saga)
	}
	if got := topics(repo.events); len(got) != 2 || got[0] != rabbitmq.CmdOrderManagementHold {
		t.Fatalf("events = %v", got)
	}
	hold := decode(t, repo.events[0])
	ref, _ := hold["creditReferral"].(map[string]any)
	if r, _ := ref["reasons"].([]any); len(r) != 1 || r[0] != "ARREARS_LIMIT_EXCEEDED" || hold["sagaId"] != "quote-1" || hold["totalPriceAmount"] != 24.0 {
		t.Errorf("hold command = %v, want the quote's cart snapshot, the quote id and the referral", hold)
	}
}

func heldSaga(step domain.SagaStep) *domain.SagaInstance {
	return &domain.SagaInstance{ID: "saga-1", CartID: "cart-1", UserID: "u1", Status: domain.SagaStatusInProgress,
		CurrentStep: step, Payload: []byte(cartWithItems), History: []byte(`[]`)}
}

// reviewRepo holds one saga and records the last write.
func reviewRepo(s *domain.SagaInstance) (*mockSagaRepository, *domain.SagaInstance, *[]domain.OutboxEvent) {
	var updated domain.SagaInstance
	var events []domain.OutboxEvent
	repo := &mockSagaRepository{
		get: func(context.Context, string) (*domain.SagaInstance, error) {
			if s == nil {
				return nil, nil
			}
			cp := *s
			return &cp, nil
		},
		update: func(_ context.Context, saga *domain.SagaInstance, e []domain.OutboxEvent) error {
			updated, events = *saga, e
			return nil
		},
	}
	return repo, &updated, &events
}

func TestHandleOrderHeld_MovesAWaitingSagaToHeldAndRecordsTheOrder(t *testing.T) {
	repo, updated, events := reviewRepo(heldSaga(domain.StepOrderHold))

	if err := NewSagaUseCase(repo, repo, nil).HandleOrderHeld(context.Background(), "saga-1", heldOrderID); err != nil {
		t.Fatal(err)
	}

	if updated.Status != domain.SagaStatusHeld || updated.CurrentStep != domain.StepOrderHold || updated.OrderID == nil || *updated.OrderID != heldOrderID {
		t.Errorf("saga = %+v, want HELD at ORDER_HOLD with the order", updated)
	}
	if h := historyEvents(t, updated); len(h) != 1 || h[0]["event"] != "credit-review-held" || h[0]["orderId"] != heldOrderID {
		t.Errorf("history = %v", h)
	}
	if got := topics(*events); len(got) != 1 || got[0] != rabbitmq.EvtOrderSagaStatusChanged {
		t.Fatalf("events = %v, want the status event", got)
	}
	status := decode(t, (*events)[0])
	if status["status"] != "HELD" || status["orderId"] != heldOrderID {
		t.Errorf("status event = %v", status)
	}
	requireContract(t, "saga.json", (*events)[0], "payload")
}

func TestHandleOrderHeld_ARepeatedOrStrayReplyChangesNothing(t *testing.T) {
	already := heldSaga(domain.StepOrderHold)
	already.Status = domain.SagaStatusHeld
	already.OrderID = ptr(heldOrderID)
	other := heldSaga(domain.StepOrderHold)
	other.Status = domain.SagaStatusHeld
	other.OrderID = ptr("0c1d2e3f-6a53-4c8e-9f55-0e0b3a8e0000")
	failed := heldSaga(domain.StepOrderHold)
	failed.Status = domain.SagaStatusFailed
	atInventory := heldSaga(domain.StepInventory)

	for name, tc := range map[string]struct {
		saga  *domain.SagaInstance
		level string
	}{
		"redelivery":                    {already, "WARN"},
		"another order for a held saga": {other, "ERROR"},
		"a failed saga":                 {failed, "ERROR"},
		"a saga past the hold":          {atInventory, "ERROR"},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			repo, _, _ := reviewRepo(tc.saga)
			repo.update = func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error {
				t.Error("saga written")
				return nil
			}
			if err := NewSagaUseCase(repo, repo, nil).HandleOrderHeld(context.Background(), "saga-1", heldOrderID); err != nil {
				t.Fatal(err)
			}
			recs := logs()
			if len(recs) != 1 || recs[0]["level"] != tc.level {
				t.Errorf("records = %v, want one %s", recs, tc.level)
			}
		})
	}
}

func TestHandleOrderHeld_ALateReplyForATimedOutSagaCancelsTheOrder(t *testing.T) {
	s := heldSaga(domain.StepOrderHold)
	s.Status = domain.SagaStatusTimedOut
	repo, updated, events := reviewRepo(s)

	if err := NewSagaUseCase(repo, repo, nil).HandleOrderHeld(context.Background(), "saga-1", heldOrderID); err != nil {
		t.Fatal(err)
	}

	if updated.Status != domain.SagaStatusTimedOut {
		t.Errorf("status = %s, want TIMED_OUT unchanged", updated.Status)
	}
	if got := topics(*events); len(got) != 1 || got[0] != rabbitmq.CmdOrderManagementCancel {
		t.Fatalf("events = %v, want the cancel", got)
	}
	cancel := decode(t, (*events)[0])
	if cancel["orderId"] != heldOrderID || cancel["sagaId"] != "saga-1" || cancel["reason"] != "SagaTimedOut" {
		t.Errorf("cancel = %v", cancel)
	}
}

func TestHandleOrderHeld_UnknownSagaAndStoreFailures(t *testing.T) {
	repo, _, _ := reviewRepo(nil)
	if err := NewSagaUseCase(repo, repo, nil).HandleOrderHeld(context.Background(), "nope", heldOrderID); err != nil {
		t.Errorf("unknown saga: %v", err)
	}
	repo, _, _ = reviewRepo(heldSaga(domain.StepOrderHold))
	repo.update = func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error { return errors.New("db") }
	if err := NewSagaUseCase(repo, repo, nil).HandleOrderHeld(context.Background(), "saga-1", heldOrderID); err == nil {
		t.Error("update error swallowed")
	}
}

func reviewed(status domain.SagaStatus, orderID string) *domain.SagaInstance {
	s := heldSaga(domain.StepOrderHold)
	s.Status = status
	s.OrderID = &orderID
	return s
}

func TestHandleOrderReviewed_ApprovalResumesTheSagaAtInventoryWithoutCreatingTheOrder(t *testing.T) {
	for _, result := range []string{"applied", "already_applied"} {
		t.Run(result, func(t *testing.T) {
			repo, updated, events := reviewRepo(reviewed(domain.SagaStatusHeld, heldOrderID))

			if err := NewSagaUseCase(repo, repo, nil).HandleOrderReviewed(context.Background(), "saga-1", heldOrderID, "approved", result, ""); err != nil {
				t.Fatal(err)
			}

			if updated.Status != domain.SagaStatusInProgress || updated.CurrentStep != domain.StepInventory || *updated.OrderID != heldOrderID {
				t.Errorf("saga = %+v, want IN_PROGRESS at INVENTORY keeping the order", updated)
			}
			if h := historyEvents(t, updated); len(h) != 1 || h[0]["event"] != "credit-review-approved" {
				t.Errorf("history = %v", h)
			}
			got := topics(*events)
			if len(got) != 2 || got[0] != rabbitmq.CmdInventoryResourceReserve || got[1] != rabbitmq.EvtOrderSagaStatusChanged {
				t.Fatalf("events = %v, want the reserve and the status event (no order create, no payment yet)", got)
			}
			reserve := decode(t, (*events)[0])
			if reserve["sagaId"] != "saga-1" || reserve["items"] == nil {
				t.Errorf("reserve = %v", reserve)
			}
			requireContract(t, "inventory.json", (*events)[0], "payload")
			requireContract(t, "saga.json", (*events)[1], "payload")
			if h := storedHeaders(t, (*events)[0]); h["X-User-ID"] != "u1" {
				t.Errorf("reserve headers = %v", h)
			}
		})
	}
}

func TestHandleOrderReviewed_RejectionFailsTheSagaWithTheReason(t *testing.T) {
	repo, updated, events := reviewRepo(reviewed(domain.SagaStatusHeld, heldOrderID))

	if err := NewSagaUseCase(repo, repo, nil).HandleOrderReviewed(context.Background(), "saga-1", heldOrderID, "rejected", "applied", ""); err != nil {
		t.Fatal(err)
	}

	if updated.Status != domain.SagaStatusFailed || updated.CurrentStep != domain.StepOrderHold {
		t.Errorf("saga = %+v, want FAILED at ORDER_HOLD", updated)
	}
	if h := historyEvents(t, updated); len(h) != 1 || h[0]["event"] != "credit-review-rejected" || h[0]["reason"] != domain.CreditReviewRejected {
		t.Errorf("history = %v", h)
	}
	if got := topics(*events); len(got) != 1 || got[0] != rabbitmq.EvtOrderSagaStatusChanged {
		t.Fatalf("events = %v, want only the status event: nothing was reserved or charged, the order is already rejected", got)
	}
	status := decode(t, (*events)[0])
	if status["status"] != "FAILED" || status["reason"] != domain.CreditReviewRejected || status["orderId"] != heldOrderID {
		t.Errorf("status event = %v", status)
	}
	requireContract(t, "saga.json", (*events)[0], "payload")
}

// A conflict means the order is no longer held (cancelled meanwhile, or already decided the other
// way): no decision can ever arrive for it, so the HELD saga must end, not wait forever holding the
// cart's single active slot.
func TestHandleOrderReviewed_AConflictFailsTheHeldSagaAndFreesTheCart(t *testing.T) {
	for _, decision := range []string{"approved", "rejected"} {
		t.Run(decision, func(t *testing.T) {
			repo, updated, events := reviewRepo(reviewed(domain.SagaStatusHeld, heldOrderID))

			if err := NewSagaUseCase(repo, repo, nil).HandleOrderReviewed(context.Background(), "saga-1", heldOrderID, decision, "conflict", ""); err != nil {
				t.Fatal(err)
			}

			if updated.Status != domain.SagaStatusFailed || !updated.Status.IsTerminal() {
				t.Errorf("saga = %+v, want a terminal FAILED saga (the cart slot is free)", updated)
			}
			if h := historyEvents(t, updated); len(h) != 1 || h[0]["event"] != "credit-review-conflict" || h[0]["reason"] != domain.CreditReviewConflict {
				t.Errorf("history = %v", h)
			}
			if got := topics(*events); len(got) != 1 || got[0] != rabbitmq.EvtOrderSagaStatusChanged {
				t.Fatalf("events = %v, want only the status event: the order is Order Management's to settle", got)
			}
			status := decode(t, (*events)[0])
			if status["status"] != "FAILED" || status["reason"] != domain.CreditReviewConflict || status["orderId"] != heldOrderID {
				t.Errorf("status event = %v", status)
			}
			requireContract(t, "saga.json", (*events)[0], "payload")
		})
	}
}

func TestHandleOrderReviewed_IgnoresWhatDoesNotFitTheSaga(t *testing.T) {
	otherOrder := "0c1d2e3f-6a53-4c8e-9f55-0e0b3a8e0000"
	for name, tc := range map[string]struct {
		saga                    *domain.SagaInstance
		order, decision, result string
		level                   string
	}{
		"a conflict for a saga that is not held": {reviewed(domain.SagaStatusInProgress, heldOrderID), heldOrderID, "approved", "conflict", "WARN"},
		"a conflict for another order":           {reviewed(domain.SagaStatusHeld, heldOrderID), otherOrder, "approved", "conflict", "ERROR"},
		"an unknown result":                      {reviewed(domain.SagaStatusHeld, heldOrderID), heldOrderID, "approved", "later", "WARN"},
		"a redelivery after resume":              {reviewed(domain.SagaStatusInProgress, heldOrderID), heldOrderID, "approved", "applied", "WARN"},
		"a failed saga":                          {reviewed(domain.SagaStatusFailed, heldOrderID), heldOrderID, "approved", "applied", "WARN"},
		"another order":                          {reviewed(domain.SagaStatusHeld, heldOrderID), otherOrder, "approved", "applied", "ERROR"},
		"an unknown decision":                    {reviewed(domain.SagaStatusHeld, heldOrderID), heldOrderID, "maybe", "applied", "ERROR"},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			repo, _, _ := reviewRepo(tc.saga)
			repo.update = func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error {
				t.Error("saga written")
				return nil
			}
			if err := NewSagaUseCase(repo, repo, nil).HandleOrderReviewed(context.Background(), "saga-1", tc.order, tc.decision, tc.result, ""); err != nil {
				t.Fatal(err)
			}
			if recs := logs(); len(recs) != 1 || recs[0]["level"] != tc.level {
				t.Errorf("records = %v, want one %s", recs, tc.level)
			}
		})
	}
}

func TestHandleOrderReviewed_UnknownSagaTimedOutSagaAndStoreFailures(t *testing.T) {
	repo, _, _ := reviewRepo(nil)
	if err := NewSagaUseCase(repo, repo, nil).HandleOrderReviewed(context.Background(), "nope", heldOrderID, "approved", "applied", ""); err != nil {
		t.Errorf("unknown saga: %v", err)
	}
	timedOut := reviewed(domain.SagaStatusTimedOut, heldOrderID)
	repo, updated, _ := reviewRepo(timedOut)
	if err := NewSagaUseCase(repo, repo, nil).HandleOrderReviewed(context.Background(), "saga-1", heldOrderID, "approved", "applied", ""); err != nil {
		t.Fatal(err)
	}
	if updated.ID != "" {
		t.Error("a timed-out saga must not be revived or written")
	}
	for _, decision := range []string{"approved", "rejected"} {
		repo, _, _ = reviewRepo(reviewed(domain.SagaStatusHeld, heldOrderID))
		repo.update = func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error { return errors.New("db") }
		if err := NewSagaUseCase(repo, repo, nil).HandleOrderReviewed(context.Background(), "saga-1", heldOrderID, decision, "applied", ""); err == nil {
			t.Errorf("%s: update error swallowed", decision)
		}
	}
}

// A saga resumed from a held order already has its order: the payment authorisation completes it
// instead of creating a second one.
func TestHandlePaymentAuthorized_ResumedSagaCompletesWithoutCreatingTheOrder(t *testing.T) {
	s := heldSaga(domain.StepPayment)
	s.OrderID = ptr(heldOrderID)
	repo, updated, events := reviewRepo(s)

	if err := NewSagaUseCase(repo, repo, nil).HandlePaymentAuthorized(context.Background(), "saga-1"); err != nil {
		t.Fatal(err)
	}

	if updated.Status != domain.SagaStatusCompleted || updated.CurrentStep != domain.StepOrderCreation || *updated.OrderID != heldOrderID {
		t.Errorf("saga = %+v, want COMPLETED with the held order", updated)
	}
	if got := topics(*events); len(got) != 1 || got[0] != rabbitmq.EvtOrderSagaStatusChanged {
		t.Fatalf("events = %v, want only the status event", got)
	}
	if status := decode(t, (*events)[0]); status["status"] != "COMPLETED" || status["orderId"] != heldOrderID {
		t.Errorf("status event = %v", status)
	}
}

// A resumed saga that later fails must not leave its (inProgress) order behind.
func TestResumedSagaFailuresCancelItsOrder(t *testing.T) {
	cases := map[string]struct {
		step domain.SagaStep
		run  func(u interface {
			HandleInventoryFailed(context.Context, string) error
			HandlePaymentDeclined(context.Context, string, string) error
			HandleInventoryReserved(context.Context, string) error
		}) error
		reason string
		status domain.SagaStatus
	}{
		"inventory failed": {domain.StepInventory, func(u interface {
			HandleInventoryFailed(context.Context, string) error
			HandlePaymentDeclined(context.Context, string, string) error
			HandleInventoryReserved(context.Context, string) error
		}) error {
			return u.HandleInventoryFailed(context.Background(), "saga-1")
		}, "InventoryFailed", domain.SagaStatusFailed},
		"payment declined": {domain.StepPayment, func(u interface {
			HandleInventoryFailed(context.Context, string) error
			HandlePaymentDeclined(context.Context, string, string) error
			HandleInventoryReserved(context.Context, string) error
		}) error {
			return u.HandlePaymentDeclined(context.Background(), "saga-1", "")
		}, "PaymentDeclined", domain.SagaStatusCompensating},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := heldSaga(tc.step)
			s.OrderID = ptr(heldOrderID)
			repo, updated, events := reviewRepo(s)
			if err := tc.run(NewSagaUseCase(repo, repo, nil)); err != nil {
				t.Fatal(err)
			}
			if updated.Status != tc.status {
				t.Errorf("status = %s, want %s", updated.Status, tc.status)
			}
			cancel := eventFor(t, *events, rabbitmq.CmdOrderManagementCancel)
			body := decode(t, cancel)
			if body["orderId"] != heldOrderID || body["sagaId"] != "saga-1" || body["reason"] != tc.reason {
				t.Errorf("cancel = %v", body)
			}
			requireContract(t, "order-management.json", cancel, "payload")
		})
	}

	t.Run("a cart that cannot be charged (compensation from the reserve step)", func(t *testing.T) {
		s := heldSaga(domain.StepInventory)
		s.Payload = []byte(`{"items":[]}`)
		s.OrderID = ptr(heldOrderID)
		repo, _, events := reviewRepo(s)
		if err := NewSagaUseCase(repo, repo, nil).HandleInventoryReserved(context.Background(), "saga-1"); err != nil {
			t.Fatal(err)
		}
		eventFor(t, *events, rabbitmq.CmdOrderManagementCancel)
	})

	t.Run("an order of a saga with none is never cancelled (the ordinary checkout)", func(t *testing.T) {
		repo, _, events := reviewRepo(heldSaga(domain.StepPayment))
		if err := NewSagaUseCase(repo, repo, nil).HandlePaymentDeclined(context.Background(), "saga-1", ""); err != nil {
			t.Fatal(err)
		}
		for _, e := range *events {
			if e.Topic == rabbitmq.CmdOrderManagementCancel {
				t.Error("cancel queued without an order")
			}
		}
	})
}

func TestTimeoutMonitor_ACancelIsQueuedForTheOrderOfAResumedSaga(t *testing.T) {
	clock := &fakeClock{now: t0}
	resumed := saga("resumed", domain.SagaStatusInProgress, domain.StepInventory, t0.Add(-6*time.Minute))
	resumed.OrderID = ptr(heldOrderID)
	plain := saga("plain", domain.SagaStatusInProgress, domain.StepInventory, t0.Add(-6*time.Minute))
	repo := newStateRepo(resumed, plain)

	if _, err := NewTimeoutMonitor(repo, repo, 5*time.Minute, time.Second, clock.Now).Tick(context.Background()); err != nil {
		t.Fatal(err)
	}

	var cancels []map[string]any
	for _, e := range repo.events {
		if e.Topic == rabbitmq.CmdOrderManagementCancel {
			cancels = append(cancels, decode(t, e))
		}
	}
	if len(cancels) != 1 || cancels[0]["sagaId"] != "resumed" || cancels[0]["orderId"] != heldOrderID || cancels[0]["reason"] != "SagaTimedOut" {
		t.Errorf("cancels = %v, want one for the resumed saga", cancels)
	}
}

// A HELD saga waits for a person, not a provider: the monitor never times it out.
func TestTimeoutMonitor_NeverTimesOutAHeldSaga(t *testing.T) {
	clock := &fakeClock{now: t0}
	repo := newStateRepo(saga("held", domain.SagaStatusHeld, domain.StepOrderHold, t0.Add(-72*time.Hour)))

	n, err := NewTimeoutMonitor(repo, repo, 5*time.Minute, time.Second, clock.Now).Tick(context.Background())

	if err != nil || n != 0 || repo.sagas["held"].Status != domain.SagaStatusHeld {
		t.Errorf("Tick = %d, %v; saga = %s, want it left HELD", n, err, repo.sagas["held"].Status)
	}
}

func TestSagaHeldIsNotTerminalAndNotPending(t *testing.T) {
	if domain.SagaStatusHeld.IsTerminal() || domain.SagaStatusHeld.IsPending() {
		t.Error("HELD holds the cart's slot and waits for a person")
	}
	for _, s := range domain.MonitoredStatuses() {
		if s == domain.SagaStatusHeld {
			t.Error("HELD must not be monitored")
		}
	}
}

func ptr[T any](v T) *T { return &v }
