package usecase

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
)

// A cart with an install fee as the shopping cart serialises it (docs/interfaces/shopping-cart.json):
// the flat fields are the recurring price, cartTotalPrice and itemPrice add the one-time fee.
func feeCart() map[string]any {
	return map[string]any{
		"id": "cart-1", "customerId": "cust-1", "status": "Active", "version": float64(3),
		"totalPriceAmount": 120.0, "totalPriceCurrency": "EUR",
		"cartTotalPrice": []any{
			map[string]any{"priceType": "recurring", "amount": 120.0, "currency": "EUR"},
			map[string]any{"priceType": "oneTime", "amount": 237.6, "netAmount": 198.0, "taxAmount": 39.6, "taxRate": 0.2, "currency": "EUR"},
		},
		"items": []any{map[string]any{
			"offeringId": "off-1", "quantity": 2.0, "unitAmount": 50.0, "price": map[string]any{"amount": 50.0, "currency": "EUR"},
			"itemPrice": []any{
				map[string]any{"priceType": "recurring", "unitPrice": 50.0, "currency": "EUR"},
				map[string]any{"priceType": "oneTime", "unitPrice": 99.0, "currency": "EUR", "taxRate": 0.2, "netAmount": 198.0, "taxAmount": 39.6},
			},
		}},
	}
}

func startedEvents(t *testing.T, cart map[string]any, referral *domain.CreditReferral) (*domain.SagaInstance, []domain.OutboxEvent) {
	t.Helper()
	var saga *domain.SagaInstance
	var events []domain.OutboxEvent
	repo := &mockSagaRepository{create: func(_ context.Context, s *domain.SagaInstance, e []domain.OutboxEvent) error {
		saga, events = s, e
		return nil
	}}
	cc := &mockCartClient{getCart: func(context.Context, string) (map[string]any, error) { return cart, nil }}
	uc := NewSagaUseCase(repo, repo, cc)
	var err error
	if referral != nil {
		err = uc.StartReferredSaga(context.Background(), "cart-1", "", testPaymentToken, *referral)
	} else {
		err = uc.StartSaga(context.Background(), "cart-1", "", testPaymentToken)
	}
	if err != nil {
		t.Fatal(err)
	}
	return saga, events
}

// The cart's one-time price is read from the priced cart the saga already loads: it is kept in the
// saga's cart snapshot and reaches the order unchanged, on the create and on the hold command.
func TestOneTimeFee_TheCartsOneTimePriceReachesTheOrderCommands(t *testing.T) {
	want := feeCart()

	t.Run("create", func(t *testing.T) {
		saga, _ := startedEvents(t, feeCart(), nil)
		saga.Status, saga.CurrentStep = domain.SagaStatusInProgress, domain.StepPayment
		var events []domain.OutboxEvent
		repo := &mockSagaRepository{
			get:    func(context.Context, string) (*domain.SagaInstance, error) { return saga, nil },
			update: func(_ context.Context, _ *domain.SagaInstance, e []domain.OutboxEvent) error { events = e; return nil },
		}
		if err := NewSagaUseCase(repo, repo, nil).HandlePaymentAuthorized(context.Background(), saga.ID); err != nil {
			t.Fatal(err)
		}
		if events[0].Topic != rabbitmq.CmdOrderManagementCreate {
			t.Fatalf("first event = %s", events[0].Topic)
		}
		cmd := decode(t, events[0])
		for _, k := range []string{"cartTotalPrice", "items"} {
			if !reflect.DeepEqual(cmd[k], want[k]) {
				t.Errorf("order create command %s = %v, want the cart's %v", k, cmd[k], want[k])
			}
		}
	})

	t.Run("hold", func(t *testing.T) {
		_, events := startedEvents(t, feeCart(), &domain.CreditReferral{Reasons: []string{"ARREARS"}})
		if events[0].Topic != rabbitmq.CmdOrderManagementHold {
			t.Fatalf("first event = %s", events[0].Topic)
		}
		cmd := decode(t, events[0])
		for _, k := range []string{"cartTotalPrice", "items"} {
			if !reflect.DeepEqual(cmd[k], want[k]) {
				t.Errorf("order hold command %s = %v, want the cart's %v", k, cmd[k], want[k])
			}
		}
	})
}

// The inventory reservation carries the items as the cart has them, itemPrice included (a provider
// may ignore it, docs/interfaces/inventory.json); an item without a fee is forwarded unchanged (its recurring entry only).
func TestOneTimeFee_TheInventoryCommandKeepsTheItemsAsTheCartHasThem(t *testing.T) {
	cart := feeCart()
	plain := map[string]any{"offeringId": "off-2", "quantity": 1.0, "unitAmount": 10.0, "price": map[string]any{"amount": 10.0, "currency": "EUR"},
		"itemPrice": []any{map[string]any{"priceType": "recurring", "unitPrice": 10.0, "currency": "EUR"}}}
	cart["items"] = append(cart["items"].([]any), plain)

	_, events := startedEvents(t, cart, nil)

	if events[0].Topic != rabbitmq.CmdInventoryResourceReserve {
		t.Fatalf("first event = %s", events[0].Topic)
	}
	items := decode(t, events[0])["items"].([]any)
	if !reflect.DeepEqual(items, cart["items"]) {
		t.Errorf("inventory items = %v, want %v", items, cart["items"])
	}
	if got := items[1].(map[string]any)["itemPrice"].([]any); len(got) != 1 {
		t.Errorf("an item without a fee keeps its single recurring itemPrice entry, got %v", got)
	}
}

// The payment step still charges the recurring gross only: the fee is not part of the amount
// (task gap-008-onetime-fee-payment charges it with the first bill).
func TestOneTimeFee_ThePaymentStepStillChargesTheRecurringGrossOnly(t *testing.T) {
	payload, _ := json.Marshal(feeCart())
	saga := &domain.SagaInstance{ID: "saga-1", CartID: "cart-1", Status: domain.SagaStatusInProgress, CurrentStep: domain.StepInventory, Payload: payload, PaymentMethodToken: testPaymentToken}
	var events []domain.OutboxEvent
	repo := &mockSagaRepository{
		get:    func(context.Context, string) (*domain.SagaInstance, error) { return saga, nil },
		update: func(_ context.Context, _ *domain.SagaInstance, e []domain.OutboxEvent) error { events = e; return nil },
	}

	if err := NewSagaUseCase(repo, repo, nil).HandleInventoryReserved(context.Background(), "saga-1"); err != nil {
		t.Fatal(err)
	}

	if events[0].Topic != rabbitmq.CmdPaymentTransactionAuthorize {
		t.Fatalf("first event = %s", events[0].Topic)
	}
	amount := decode(t, events[0])["amount"].(map[string]any)
	if amount["value"] != 120.0 {
		t.Errorf("authorised amount = %v, want the recurring gross 120 (the fee is not charged here)", amount["value"])
	}
}

func feeQuote() domain.AcceptedQuote {
	return domain.AcceptedQuote{
		QuoteID: "11111111-1111-1111-1111-111111111111", CartID: "cart-1", CartVersion: 3, CustomerID: "cust-1",
		Items: []domain.QuoteItem{{
			ID: "i1", OfferingID: "off-1", Quantity: 2, UnitAmount: 50, Currency: "EUR",
			OneTime: &domain.QuoteOneTime{UnitAmount: 99, TaxRate: 0.2, Net: 198, Tax: 39.6},
		}},
		Totals: domain.QuoteTotals{
			Net: 100, Tax: 20, Gross: 120, TaxRate: 0.2, Currency: "EUR",
			OneTime: &domain.QuoteOneTimeTotal{Net: 198, Tax: 39.6, Gross: 237.6, TaxRate: 0.2},
		},
	}
}

// A quote handover keeps the fee in the saga's snapshot, on the create path (inventory reserve
// first) and on the hold command of a referred customer, and Credit Check is asked about the
// recurring gross only, as the cart checkout asks it.
func TestOneTimeFee_AQuoteHandoverCarriesTheFeeAndAssessesTheRecurringGross(t *testing.T) {
	for _, tc := range []struct {
		name     string
		decision string
		topic    string
	}{
		{"approved", domain.CreditApproved, rabbitmq.CmdInventoryResourceReserve},
		{"referred", domain.CreditReferred, rabbitmq.CmdOrderManagementHold},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRejectionRepo()
			credit := &mockCreditClient{decision: tc.decision}
			if _, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(credit)).StartSagaFromQuote(context.Background(), feeQuote()); err != nil {
				t.Fatal(err)
			}
			if got := credit.calls[0].MonthlyAmount; got != 120 {
				t.Errorf("credit assessed %v, want the recurring gross 120", got)
			}
			if repo.events[0].Topic != tc.topic {
				t.Fatalf("first event = %s, want %s", repo.events[0].Topic, tc.topic)
			}
			var cart map[string]any
			if err := json.Unmarshal(repo.saga.Payload, &cart); err != nil {
				t.Fatal(err)
			}
			total := cart["cartTotalPrice"].([]any)
			if total[1].(map[string]any)["amount"] != 237.6 {
				t.Errorf("cartTotalPrice = %v", total)
			}
			if _, has := cart["items"].([]any)[0].(map[string]any)["itemPrice"]; !has {
				t.Error("the fee item lost its itemPrice")
			}
			if tc.topic == rabbitmq.CmdOrderManagementHold {
				if !reflect.DeepEqual(decode(t, repo.events[0])["cartTotalPrice"], cart["cartTotalPrice"]) {
					t.Error("the hold command lost the fee")
				}
			}
		})
	}
}
