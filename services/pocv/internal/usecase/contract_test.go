package usecase

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/contract"
	"tmf/services/pocv/internal/core/domain"
)

// The commands pocv produces must match docs/interfaces/*.json: a consumer written to the contract
// (mock-billing, a real provider) would otherwise fail against pocv.
func requireContract(t *testing.T, file string, ev domain.OutboxEvent, section string) {
	t.Helper()
	spec, err := contract.Load(file, ev.Topic, section)
	if err != nil {
		t.Fatal(err)
	}
	if err := contract.Validate(spec, ev.Payload); err != nil {
		t.Errorf("%s payload %s violates docs/interfaces/%s: %v", ev.Topic, ev.Payload, file, err)
	}
}

func eventFor(t *testing.T, events []domain.OutboxEvent, topic string) domain.OutboxEvent {
	t.Helper()
	for _, e := range events {
		if e.Topic == topic {
			return e
		}
	}
	t.Fatalf("no %s event among %d", topic, len(events))
	return domain.OutboxEvent{}
}

func TestProducedCommandsMatchInterfaceContracts(t *testing.T) {
	ctx := context.Background()
	var captured []domain.OutboxEvent
	capture := func(_ context.Context, _ *domain.SagaInstance, events []domain.OutboxEvent) error {
		captured = events
		return nil
	}
	inStep := func(step domain.SagaStep, cart string) func(context.Context, string) (*domain.SagaInstance, error) {
		return func(context.Context, string) (*domain.SagaInstance, error) {
			return &domain.SagaInstance{ID: "saga-1", CartID: "cart-1", Status: domain.SagaStatusInProgress,
				CurrentStep: step, Payload: []byte(cart)}, nil
		}
	}

	t.Run("reserve", func(t *testing.T) {
		repo := &mockSagaRepository{
			getByCartID: func(context.Context, string) (*domain.SagaInstance, error) { return nil, nil },
			create:      capture,
		}
		cart := &mockCartClient{getCart: func(context.Context, string) (map[string]any, error) {
			return map[string]any{"items": []any{map[string]any{"offeringId": "o1", "quantity": 1}}}, nil
		}}
		if err := NewSagaUseCase(repo, repo, cart).StartSaga(ctx, "cart-1", ""); err != nil {
			t.Fatal(err)
		}
		requireContract(t, "inventory.json", eventFor(t, captured, rabbitmq.CmdInventoryResourceReserve), "payload")
	})

	t.Run("authorize", func(t *testing.T) {
		for name, cart := range map[string]string{
			"cart currency":    `{"totalPriceAmount":12.5,"totalPriceCurrency":"USD"}`,
			"default currency": `{"totalPriceAmount":12.5}`,
		} {
			repo := &mockSagaRepository{get: inStep(domain.StepInventory, cart), update: capture}
			if err := NewSagaUseCase(repo, repo, nil).HandleInventoryReserved(ctx, "saga-1"); err != nil {
				t.Fatal(err)
			}
			ev := eventFor(t, captured, rabbitmq.CmdPaymentTransactionAuthorize)
			requireContract(t, "billing.json", ev, "payload")

			var got struct {
				Amount struct {
					Value    float64
					Currency string
				}
				Description string
			}
			if err := json.Unmarshal(ev.Payload, &got); err != nil {
				t.Fatal(err)
			}
			want := "EUR"
			if name == "cart currency" {
				want = "USD"
			}
			if got.Amount.Value != 12.5 || got.Amount.Currency != want || got.Description != "Checkout of cart cart-1" {
				t.Errorf("%s: unexpected payload %s", name, ev.Payload)
			}
		}
	})

	t.Run("release", func(t *testing.T) {
		repo := &mockSagaRepository{get: inStep(domain.StepPayment, `{}`), update: capture}
		if err := NewSagaUseCase(repo, repo, nil).HandlePaymentDeclined(ctx, "saga-1"); err != nil {
			t.Fatal(err)
		}
		requireContract(t, "inventory.json", eventFor(t, captured, rabbitmq.CmdInventoryResourceRelease), "payload")
	})

	t.Run("void", func(t *testing.T) {
		requireContract(t, "billing.json", voidTimedOutPayment(ctx, &domain.SagaInstance{ID: "saga-1"}), "payload")
	})

	t.Run("missing amount and currency are logged", func(t *testing.T) {
		logs := captureLogs(t)
		repo := &mockSagaRepository{get: inStep(domain.StepInventory, `{}`), update: capture}
		if err := NewSagaUseCase(repo, repo, nil).HandleInventoryReserved(ctx, "saga-1"); err != nil {
			t.Fatal(err)
		}
		var currencyWarn, amountWarn bool
		for _, rec := range logs() {
			msg, _ := rec["msg"].(string)
			currencyWarn = currencyWarn || (rec["level"] == "WARN" && strings.Contains(msg, "totalPriceCurrency") && rec["currency"] == "EUR")
			amountWarn = amountWarn || (rec["level"] == "WARN" && strings.Contains(msg, "totalPriceAmount"))
		}
		if !currencyWarn || !amountWarn {
			t.Errorf("want WARN for the defaulted currency and the missing amount, got %v", logs())
		}
	})

	t.Run("negative amount is logged, a free cart is not", func(t *testing.T) {
		for payload, wantWarn := range map[string]bool{
			`{"totalPriceAmount":-1,"totalPriceCurrency":"EUR"}`: true,
			`{"totalPriceAmount":0,"totalPriceCurrency":"EUR"}`:  false,
		} {
			logs := captureLogs(t)
			repo := &mockSagaRepository{get: inStep(domain.StepInventory, payload), update: capture}
			if err := NewSagaUseCase(repo, repo, nil).HandleInventoryReserved(ctx, "saga-1"); err != nil {
				t.Fatal(err)
			}
			var amountWarn bool
			for _, rec := range logs() {
				msg, _ := rec["msg"].(string)
				amountWarn = amountWarn || (rec["level"] == "WARN" && strings.Contains(msg, "totalPriceAmount"))
			}
			if amountWarn != wantWarn {
				t.Errorf("payload %s: amount WARN = %v, want %v (%v)", payload, amountWarn, wantWarn, logs())
			}
		}
	})
}
