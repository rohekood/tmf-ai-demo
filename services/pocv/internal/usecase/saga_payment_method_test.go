package usecase

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
)

// runPaymentStep drives the PAYMENT step for saga and returns the saga as stored, the events and
// everything that was logged.
func runPaymentStep(t *testing.T, saga *domain.SagaInstance) (*domain.SagaInstance, []domain.OutboxEvent, string) {
	t.Helper()
	var stored *domain.SagaInstance
	var events []domain.OutboxEvent
	repo := &mockSagaRepository{
		get: func(context.Context, string) (*domain.SagaInstance, error) { return saga, nil },
		update: func(_ context.Context, s *domain.SagaInstance, e []domain.OutboxEvent) error {
			c := *s
			stored, events = &c, e
			return nil
		},
	}
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(old)
	if err := NewSagaUseCase(repo, repo, nil).HandleInventoryReserved(context.Background(), saga.ID); err != nil {
		t.Fatal(err)
	}
	return stored, events, logs.String()
}

func hasTopic(events []domain.OutboxEvent, topic string) bool {
	for _, e := range events {
		if e.Topic == topic {
			return true
		}
	}
	return false
}

// The payment command carries the customer's token as the checkout gave it, never a constant, and
// the saga lets go of the token once the command holds it.
func TestPaymentStepSendsTheCheckoutsToken(t *testing.T) {
	for _, tok := range []string{testPaymentToken, "pm_1Abc23XyZ:live-9.v2"} {
		saga := inventoryStep(`{"totalPriceAmount":10}`, nil)
		saga.PaymentMethodToken = tok
		stored, events, logs := runPaymentStep(t, saga)
		var cmd map[string]any
		if err := json.Unmarshal(eventFor(t, events, rabbitmq.CmdPaymentTransactionAuthorize).Payload, &cmd); err != nil {
			t.Fatal(err)
		}
		if cmd["paymentMethodToken"] != tok {
			t.Errorf("paymentMethodToken = %v, want %q", cmd["paymentMethodToken"], tok)
		}
		if stored.PaymentMethodToken != "" {
			t.Errorf("the saga still holds the token after sending it: %q", stored.PaymentMethodToken)
		}
		if strings.Contains(logs, tok) {
			t.Errorf("a log line carries the token: %s", logs)
		}
		for _, e := range events {
			if e.Topic != rabbitmq.CmdPaymentTransactionAuthorize && strings.Contains(string(e.Payload), tok) {
				t.Errorf("%s carries the token: %s", e.Topic, e.Payload)
			}
		}
	}
}

func TestPaymentStepOfAFreeCartNeedsAndSendsNoToken(t *testing.T) {
	for _, tok := range []string{"", testPaymentToken} {
		saga := inventoryStep(`{"totalPriceAmount":0}`, nil)
		saga.PaymentMethodToken = tok
		stored, events, _ := runPaymentStep(t, saga)
		var cmd map[string]any
		if err := json.Unmarshal(eventFor(t, events, rabbitmq.CmdPaymentTransactionAuthorize).Payload, &cmd); err != nil {
			t.Fatal(err)
		}
		if _, ok := cmd["paymentMethodToken"]; ok {
			t.Errorf("a free cart's command must carry no token, got %v", cmd)
		}
		if cmd["amount"].(map[string]any)["value"] != float64(0) {
			t.Errorf("amount = %v, want the free cart's 0", cmd["amount"])
		}
		if stored.PaymentMethodToken != "" || stored.Status != domain.SagaStatusInProgress {
			t.Errorf("token %q status %s, want none and IN_PROGRESS", stored.PaymentMethodToken, stored.Status)
		}
	}
}

// A cart with something to pay and no usable token is never charged with a stand-in: the PAYMENT
// step fails as not attempted and the saga compensates (releases the inventory), whatever the
// token is wrong with, and the log never holds it.
func TestPaymentStepRefusesAMissingOrMalformedToken(t *testing.T) {
	for name, tc := range map[string]struct{ token, reason string }{
		"missing":          {"", domain.DeclinePaymentMethodMissing},
		"too short":        {"tkn_1", domain.DeclinePaymentMethodInvalid},
		"free text":        {"my card is 4111", domain.DeclinePaymentMethodInvalid},
		"a card number":    {"4111111111111111", domain.DeclinePaymentMethodInvalid},
		"the old constant": {"tok_visa_mock", ""}, // well-formed: only its shape is judged, see below
	} {
		t.Run(name, func(t *testing.T) {
			saga := inventoryStep(`{"totalPriceAmount":10}`, nil)
			saga.PaymentMethodToken = tc.token
			stored, events, logs := runPaymentStep(t, saga)
			if tc.reason == "" {
				if !hasTopic(events, rabbitmq.CmdPaymentTransactionAuthorize) {
					t.Fatal("a well-formed token is sent as it is")
				}
				return
			}
			if hasTopic(events, rabbitmq.CmdPaymentTransactionAuthorize) {
				t.Fatalf("a payment command was sent without a usable token: %+v", events)
			}
			if !hasTopic(events, rabbitmq.CmdInventoryResourceRelease) {
				t.Errorf("the reserved inventory must be released, events %+v", events)
			}
			if stored.Status != domain.SagaStatusCompensating || stored.CurrentStep != domain.StepPayment {
				t.Errorf("status %s step %s, want COMPENSATING at PAYMENT", stored.Status, stored.CurrentStep)
			}
			if stored.PaymentMethodToken != "" {
				t.Errorf("a refused token is not kept: %q", stored.PaymentMethodToken)
			}
			var history []map[string]any
			if err := json.Unmarshal(stored.History, &history); err != nil || len(history) != 1 {
				t.Fatalf("history %s: %v", stored.History, err)
			}
			if history[0]["reason"] != domain.FailurePaymentNotAttempted || history[0]["declineReason"] != tc.reason {
				t.Errorf("history entry %v, want %s / %s", history[0], domain.FailurePaymentNotAttempted, tc.reason)
			}
			if tc.token != "" && strings.Contains(logs, tc.token) {
				t.Errorf("the log carries the refused token %q: %s", tc.token, logs)
			}
			if !strings.Contains(logs, "no usable payment method token") {
				t.Errorf("the refusal is not logged: %s", logs)
			}
		})
	}
}

// A saga that is started with a token keeps it beside, not in, the cart: the cart goes to Order
// Management and the saga query, the events to the broker.
func TestStartedSagaKeepsTheTokenOutOfEveryPayload(t *testing.T) {
	cart := &mockCartClient{getCart: func(context.Context, string) (map[string]any, error) {
		return map[string]any{"items": []any{"i"}, "totalPriceAmount": 10.0}, nil
	}}
	for name, start := range map[string]func(*sagaUseCaseTestRepo) error{
		"checkout": func(r *sagaUseCaseTestRepo) error {
			return NewSagaUseCase(r.repo, r.repo, cart).StartSaga(context.Background(), "cart-1", "saga-1", testPaymentToken)
		},
		"referred checkout": func(r *sagaUseCaseTestRepo) error {
			return NewSagaUseCase(r.repo, r.repo, cart).StartReferredSaga(context.Background(), "cart-1", "saga-1", testPaymentToken, referral("ARREARS"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := &sagaUseCaseTestRepo{}
			r.repo = &mockSagaRepository{create: func(_ context.Context, s *domain.SagaInstance, e []domain.OutboxEvent) error {
				r.saga, r.events = s, e
				return nil
			}}
			if err := start(r); err != nil {
				t.Fatal(err)
			}
			if r.saga.PaymentMethodToken != testPaymentToken {
				t.Errorf("saga token = %q", r.saga.PaymentMethodToken)
			}
			if strings.Contains(string(r.saga.Payload), testPaymentToken) {
				t.Errorf("the cart payload carries the token: %s", r.saga.Payload)
			}
			for _, e := range r.events {
				if strings.Contains(string(e.Payload), testPaymentToken) {
					t.Errorf("%s carries the token: %s", e.Topic, e.Payload)
				}
			}
			whole, _ := json.Marshal(r.saga)
			if strings.Contains(string(whole), testPaymentToken) || strings.Contains(strings.ToLower(string(whole)), "paymentmethodtoken") {
				t.Errorf("the saga query reply carries the token: %s", whole)
			}
		})
	}
}

type sagaUseCaseTestRepo struct {
	repo   *mockSagaRepository
	saga   *domain.SagaInstance
	events []domain.OutboxEvent
}

// A quote handover has no customer to capture a payment method from: its saga holds none, so a
// quote with something to pay is refused at the PAYMENT step (docs/design/04_order_capture_saga.md).
func TestQuoteHandoverHasNoPaymentMethod(t *testing.T) {
	var saga *domain.SagaInstance
	repo := &mockSagaRepository{create: func(_ context.Context, s *domain.SagaInstance, _ []domain.OutboxEvent) error {
		saga = s
		return nil
	}}
	approve := &mockCreditClient{decision: domain.CreditApproved}
	if _, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(approve)).StartSagaFromQuote(context.Background(), quoteFixture()); err != nil {
		t.Fatal(err)
	}
	if saga.PaymentMethodToken != "" {
		t.Fatalf("token %q", saga.PaymentMethodToken)
	}
	saga.Status, saga.CurrentStep = domain.SagaStatusInProgress, domain.StepInventory
	stored, events, _ := runPaymentStep(t, saga)
	if hasTopic(events, rabbitmq.CmdPaymentTransactionAuthorize) || stored.Status != domain.SagaStatusCompensating {
		t.Errorf("a quote without a payment method must not be charged: status %s, events %+v", stored.Status, events)
	}
}
