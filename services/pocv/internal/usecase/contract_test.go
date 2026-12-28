package usecase

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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
				CurrentStep: step, Payload: []byte(cart), PaymentMethodToken: testPaymentToken}, nil
		}
	}

	t.Run("reserve", func(t *testing.T) {
		repo := &mockSagaRepository{
			getByCartID: func(context.Context, string) (*domain.SagaInstance, error) { return nil, nil },
			create:      capture,
		}
		cart := &mockCartClient{getCart: func(context.Context, string) (map[string]any, error) {
			// The shape shopping-cart snapshots: domain.CartItem marshals to exactly these keys.
			item := map[string]any{
				"id": "i1", "cartId": "cart-1", "offeringId": "o1", "quantity": 1,
				"unitPrice": 10.0, "unitAmount": 10.0, "currency": "EUR",
				"productConfig": map[string]any{}, "price": map[string]any{"amount": 10.0, "currency": "EUR"},
				"itemPrice": []any{map[string]any{"priceType": "recurring", "unitPrice": 10.0, "currency": "EUR"}},
			}
			return map[string]any{"items": []any{item}}, nil
		}}
		if err := NewSagaUseCase(repo, repo, cart).StartSaga(ctx, "cart-1", "", testPaymentToken); err != nil {
			t.Fatal(err)
		}
		requireContract(t, "inventory.json", eventFor(t, captured, rabbitmq.CmdInventoryResourceReserve), "payload")
	})

	// The item of a fee cart carries the oneTime entry too, with its tax keys (optional in the contract).
	t.Run("reserve with a one-time fee", func(t *testing.T) {
		repo := &mockSagaRepository{
			getByCartID: func(context.Context, string) (*domain.SagaInstance, error) { return nil, nil },
			create:      capture,
		}
		cart := &mockCartClient{getCart: func(context.Context, string) (map[string]any, error) {
			item := map[string]any{
				"id": "i1", "cartId": "cart-1", "offeringId": "o1", "quantity": 1,
				"unitPrice": 10.0, "unitAmount": 10.0, "currency": "EUR",
				"productConfig": map[string]any{}, "price": map[string]any{"amount": 10.0, "currency": "EUR"},
				"itemPrice": []any{
					map[string]any{"priceType": "recurring", "unitPrice": 10.0, "currency": "EUR"},
					map[string]any{"priceType": "oneTime", "unitPrice": 99.0, "currency": "EUR", "taxRate": 0.2, "netAmount": 99.0, "taxAmount": 19.8},
				},
			}
			return map[string]any{"items": []any{item}}, nil
		}}
		if err := NewSagaUseCase(repo, repo, cart).StartSaga(ctx, "cart-1", "", testPaymentToken); err != nil {
			t.Fatal(err)
		}
		requireContract(t, "inventory.json", eventFor(t, captured, rabbitmq.CmdInventoryResourceReserve), "payload")
	})

	t.Run("authorize", func(t *testing.T) {
		for name, cart := range map[string]string{
			"cart currency":         `{"totalPriceAmount":12.5,"totalPriceCurrency":"USD"}`,
			"default currency":      `{"totalPriceAmount":12.5}`,
			"blank-padded currency": `{"totalPriceAmount":12.5,"totalPriceCurrency":"   "}`,
			"padded cart currency":  `{"totalPriceAmount":12.5,"totalPriceCurrency":" USD "}`,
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
			if name == "cart currency" || name == "padded cart currency" {
				want = "USD"
			}
			if got.Amount.Value != 12.5 || got.Amount.Currency != want || got.Description != "Checkout of cart cart-1" {
				t.Errorf("%s: unexpected payload %s", name, ev.Payload)
			}
		}
	})

	// With the Pricing service the cart's totalPriceAmount is the GROSS (net 10 + tax 2.4): the
	// payment authorizes exactly that, not the net.
	t.Run("authorize charges the gross", func(t *testing.T) {
		cart := `{"status":"Active","totalPriceAmount":12.4,"totalNetAmount":10,"totalTaxAmount":2.4,"taxRate":0.24,"totalPriceCurrency":"EUR"}`
		repo := &mockSagaRepository{get: inStep(domain.StepInventory, cart), update: capture}
		if err := NewSagaUseCase(repo, repo, nil).HandleInventoryReserved(ctx, "saga-1"); err != nil {
			t.Fatal(err)
		}
		var got struct{ Amount struct{ Value float64 } }
		if err := json.Unmarshal(eventFor(t, captured, rabbitmq.CmdPaymentTransactionAuthorize).Payload, &got); err != nil {
			t.Fatal(err)
		}
		if got.Amount.Value != 12.4 {
			t.Errorf("authorized %v, want the gross 12.4", got.Amount.Value)
		}
	})

	t.Run("release", func(t *testing.T) {
		repo := &mockSagaRepository{get: inStep(domain.StepPayment, `{}`), update: capture}
		if err := NewSagaUseCase(repo, repo, nil).HandlePaymentDeclined(ctx, "saga-1", ""); err != nil {
			t.Fatal(err)
		}
		requireContract(t, "inventory.json", eventFor(t, captured, rabbitmq.CmdInventoryResourceRelease), "payload")
	})

	t.Run("void", func(t *testing.T) {
		requireContract(t, "billing.json", voidTimedOutPayment(ctx, &domain.SagaInstance{ID: "saga-1"}), "payload")
	})

	t.Run("missing currency is defaulted and logged", func(t *testing.T) {
		logs := captureLogs(t)
		repo := &mockSagaRepository{get: inStep(domain.StepInventory, `{"totalPriceAmount":1}`), update: capture}
		if err := NewSagaUseCase(repo, repo, nil).HandleInventoryReserved(ctx, "saga-1"); err != nil {
			t.Fatal(err)
		}
		var currencyWarn bool
		for _, rec := range logs() {
			msg, _ := rec["msg"].(string)
			currencyWarn = currencyWarn || (rec["level"] == "WARN" && strings.Contains(msg, "totalPriceCurrency") && rec["currency"] == "EUR")
		}
		if !currencyWarn {
			t.Errorf("want WARN for the defaulted currency, got %v", logs())
		}
	})

	// A cart with no usable total cannot be charged: the PAYMENT step fails and the saga
	// compensates (releases the inventory) instead of sending a command the provider can only
	// decline. A free cart (0) is legal and is sent.
	for payload, wantFail := range map[string]bool{
		`{"totalPriceCurrency":"EUR"}`:                                            true,  // absent
		`{"totalPriceAmount":null,"totalPriceCurrency":"EUR"}`:                    true,  // null
		`{"totalPriceAmount":"12","totalPriceCurrency":"EUR"}`:                    true,  // not a number
		`{"totalPriceAmount":-1,"totalPriceCurrency":"EUR"}`:                      true,  // negative
		`{"totalPriceAmount":0,"totalPriceCurrency":"EUR"}`:                       false, // free
		`{"status":"Pricing","totalPriceAmount":12.4,"totalPriceCurrency":"EUR"}`: true,  // Pricing has not answered: not the gross yet
		`{"status":"Active","totalPriceAmount":12.4,"totalPriceCurrency":"EUR"}`:  false,
	} {
		t.Run("total "+payload, func(t *testing.T) {
			logs := captureLogs(t)
			captured = nil
			var saved *domain.SagaInstance
			repo := &mockSagaRepository{get: inStep(domain.StepInventory, payload),
				update: func(_ context.Context, s *domain.SagaInstance, events []domain.OutboxEvent) error {
					saved = s
					captured = events
					return nil
				}}
			if err := NewSagaUseCase(repo, repo, nil).HandleInventoryReserved(ctx, "saga-1"); err != nil {
				t.Fatal(err)
			}
			var authorized, released bool
			for _, e := range captured {
				authorized = authorized || e.Topic == rabbitmq.CmdPaymentTransactionAuthorize
				released = released || e.Topic == rabbitmq.CmdInventoryResourceRelease
			}
			if wantFail {
				if authorized || !released {
					t.Errorf("want the release and no authorize, got %v", captured)
				}
				if saved.Status != domain.SagaStatusCompensating || saved.CurrentStep != domain.StepPayment {
					t.Errorf("saga is %s at %s, want COMPENSATING at PAYMENT", saved.Status, saved.CurrentStep)
				}
				requireContract(t, "inventory.json", eventFor(t, captured, rabbitmq.CmdInventoryResourceRelease), "payload")
				requireContract(t, "saga.json", eventFor(t, captured, rabbitmq.EvtOrderSagaStatusChanged), "payload")
				// Not a decline: its own code, so the customer is not told to check payment details.
				if got := saved.FailureReason(); got != "" {
					t.Errorf("COMPENSATING saga reports failureReason %q", got)
				}
				var hist []map[string]any
				_ = json.Unmarshal(saved.History, &hist)
				if last := hist[len(hist)-1]; last["reason"] != domain.FailurePaymentNotAttempted {
					t.Errorf("history reason = %v, want %s", last["reason"], domain.FailurePaymentNotAttempted)
				}
				var logged bool
				for _, rec := range logs() {
					msg, _ := rec["msg"].(string)
					logged = logged || (rec["level"] == "ERROR" && strings.Contains(msg, "totalPriceAmount"))
				}
				if !logged {
					t.Errorf("want an ERROR log for the failed step, got %v", logs())
				}
			} else if !authorized || released || saved.Status != domain.SagaStatusInProgress {
				t.Errorf("free cart: want authorize and no release, got %v (%s)", captured, saved.Status)
			}
		})
	}
}

// Every evt.order.saga.status.changed pocv emits, through each saga transition, matches
// docs/interfaces/saga.json: the BFF forwards it to the user's /ws/events connection as is.
func TestStatusEventsMatchInterfaceContract(t *testing.T) {
	ctx := context.Background()
	var captured []domain.OutboxEvent
	capture := func(_ context.Context, _ *domain.SagaInstance, events []domain.OutboxEvent) error {
		captured = events
		return nil
	}
	saga := func(status domain.SagaStatus, step domain.SagaStep, cart string) func(context.Context, string) (*domain.SagaInstance, error) {
		return func(context.Context, string) (*domain.SagaInstance, error) {
			return &domain.SagaInstance{ID: "saga-1", CartID: "cart-1", Status: status, CurrentStep: step, Payload: []byte(cart), PaymentMethodToken: testPaymentToken}, nil
		}
	}
	paid := `{"totalPriceAmount":10,"totalPriceCurrency":"EUR"}`

	for name, run := range map[string]func() error{
		"started": func() error {
			repo := &mockSagaRepository{
				getByCartID: func(context.Context, string) (*domain.SagaInstance, error) { return nil, nil },
				create:      capture,
			}
			cart := &mockCartClient{getCart: func(context.Context, string) (map[string]any, error) { return map[string]any{}, nil }}
			return NewSagaUseCase(repo, repo, cart).StartSaga(ctx, "cart-1", "", testPaymentToken)
		},
		"inventory reserved": func() error {
			repo := &mockSagaRepository{get: saga(domain.SagaStatusInProgress, domain.StepInventory, paid), update: capture}
			return NewSagaUseCase(repo, repo, nil).HandleInventoryReserved(ctx, "saga-1")
		},
		"inventory failed": func() error {
			repo := &mockSagaRepository{get: saga(domain.SagaStatusInProgress, domain.StepInventory, paid), update: capture}
			return NewSagaUseCase(repo, repo, nil).HandleInventoryFailed(ctx, "saga-1")
		},
		"payment authorized": func() error {
			repo := &mockSagaRepository{get: saga(domain.SagaStatusInProgress, domain.StepPayment, paid), update: capture}
			return NewSagaUseCase(repo, repo, nil).HandlePaymentAuthorized(ctx, "saga-1")
		},
		"payment declined": func() error {
			repo := &mockSagaRepository{get: saga(domain.SagaStatusInProgress, domain.StepPayment, paid), update: capture}
			return NewSagaUseCase(repo, repo, nil).HandlePaymentDeclined(ctx, "saga-1", "")
		},
		"inventory released": func() error {
			repo := &mockSagaRepository{get: saga(domain.SagaStatusCompensating, domain.StepPayment, paid), update: capture}
			return NewSagaUseCase(repo, repo, nil).HandleInventoryReleased(ctx, "saga-1")
		},
		"order created (carries orderId)": func() error {
			repo := &mockSagaRepository{get: saga(domain.SagaStatusInProgress, domain.StepOrderCreation, paid), update: capture}
			return NewSagaUseCase(repo, repo, nil).HandleOrderCreated(ctx, "saga-1", "order-1")
		},
	} {
		captured = nil
		if err := run(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		ev := eventFor(t, captured, rabbitmq.EvtOrderSagaStatusChanged)
		requireContract(t, "saga.json", ev, "payload")
		// The optional orderId is emitted once the order exists, and not before.
		if has := strings.Contains(string(ev.Payload), `"orderId":"order-1"`); has != strings.HasPrefix(name, "order created") {
			t.Errorf("%s: status event %s: orderId present = %v", name, ev.Payload, has)
		}
	}
}

// pocv reads the recurring VAT rate of an accepted quote (items[].taxRate, docs/interfaces/quote.json)
// and puts it on the recurring itemPrice entry of the cart snapshot, the key Rating reads there:
// an order started from a quote is rated like one started from a cart. An unknown rate stays
// absent, so Rating dead-letters it instead of rating an invented 0%.
func TestAcceptedQuoteRecurringTaxRateMatchesTheContracts(t *testing.T) {
	spec, err := contract.Load("quote.json", rabbitmq.EvtQuoteAccepted, "payload")
	if err != nil {
		t.Fatal(err)
	}
	if items := spec.(map[string]any)["items"].(string); !strings.Contains(items, "taxRate? (VAT rate") {
		t.Errorf("quote.json does not document items[].taxRate: %s", items)
	}

	rating, err := os.ReadFile(filepath.Join("..", "..", "..", "rating", "internal", "core", "domain", "domain.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range []string{`json:"taxRate"`, `json:"priceType"`, `json:"unitPrice"`} {
		if !strings.Contains(string(rating), tag) {
			t.Errorf("Rating no longer reads %s", tag)
		}
	}

	var q domain.AcceptedQuote
	if err := json.Unmarshal([]byte(`{"quoteId":"q","cartId":"c","customerId":"u","items":[
		{"id":"i","offeringId":"o","quantity":1,"unitAmount":10,"currency":"EUR","taxRate":0.24}]}`), &q); err != nil {
		t.Fatal(err)
	}
	entry := q.CartSnapshot()["items"].([]any)[0].(map[string]any)["itemPrice"].([]any)[0].(map[string]any)
	if entry["priceType"] != "recurring" || entry["taxRate"] != 0.24 {
		t.Errorf("recurring entry = %v, want taxRate 0.24", entry)
	}
}
