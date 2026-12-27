package usecase

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
)

// authorizeCommand runs the PAYMENT step for a saga with the cart payload and returns the
// cmd.payment.transaction.authorize payload as a map and as raw JSON.
func authorizeCommand(t *testing.T, saga *domain.SagaInstance) (map[string]any, string) {
	t.Helper()
	var events []domain.OutboxEvent
	repo := &mockSagaRepository{
		get:    func(context.Context, string) (*domain.SagaInstance, error) { return saga, nil },
		update: func(_ context.Context, _ *domain.SagaInstance, e []domain.OutboxEvent) error { events = e; return nil },
	}
	if err := NewSagaUseCase(repo, repo, nil).HandleInventoryReserved(context.Background(), saga.ID); err != nil {
		t.Fatal(err)
	}
	raw := eventFor(t, events, rabbitmq.CmdPaymentTransactionAuthorize).Payload
	var cmd map[string]any
	if err := json.Unmarshal(raw, &cmd); err != nil {
		t.Fatal(err)
	}
	return cmd, string(raw)
}

func inventoryStep(payload string, customer *string) *domain.SagaInstance {
	return &domain.SagaInstance{
		ID: "6f1c0e1e-8f0e-4a43-b9c4-6a7b8c9d0e1f", CartID: "cart-1", CustomerID: customer,
		Status: domain.SagaStatusInProgress, CurrentStep: domain.StepInventory,
		Payload: []byte(payload), UpdatedAt: time.Now(), PaymentMethodToken: testPaymentToken,
	}
}

// Account Payment books the payment on the customer's billing account, so the command names the
// customer: the cart snapshot's customerId (the checkout does not fill the saga's own column), or
// that column when the snapshot has none. The saga id is the idempotency key.
func TestAuthorizeCommandNamesTheCustomer(t *testing.T) {
	col := "col-customer"
	for name, tc := range map[string]struct {
		saga *domain.SagaInstance
		want any
	}{
		"cart customer":                  {inventoryStep(`{"customerId":"cart-customer","totalPriceAmount":10}`, nil), "cart-customer"},
		"cart customer wins":             {inventoryStep(`{"customerId":" cart-customer ","totalPriceAmount":10}`, &col), "cart-customer"},
		"saga column when cart has none": {inventoryStep(`{"totalPriceAmount":10}`, &col), "col-customer"},
		"blank cart customer":            {inventoryStep(`{"customerId":"  ","totalPriceAmount":10}`, &col), "col-customer"},
		"no customer at all":             {inventoryStep(`{"totalPriceAmount":10}`, nil), nil},
	} {
		t.Run(name, func(t *testing.T) {
			cmd, _ := authorizeCommand(t, tc.saga)
			if got := cmd["customerId"]; got != tc.want {
				t.Errorf("customerId = %v, want %v", got, tc.want)
			}
			if cmd["sagaId"] != tc.saga.ID {
				t.Errorf("sagaId = %v, want the saga id (the idempotency key)", cmd["sagaId"])
			}
		})
	}
}

// Money is sent in whole cents: a gross that carries float noise (12.3 + 0.000000000000001) would
// be refused by Account Payment, which never rounds an amount.
func TestAuthorizeCommandAmountIsRoundedToCents(t *testing.T) {
	for in, want := range map[string]string{
		`12.300000000000001`: `12.3`,
		`36.3`:               `36.3`,
		`0`:                  `0`,
		`1000.01`:            `1000.01`,
		`0.1`:                `0.1`,
	} {
		_, raw := authorizeCommand(t, inventoryStep(`{"totalPriceAmount":`+in+`}`, nil))
		var got struct {
			Amount struct {
				Value json.Number `json:"value"`
			} `json:"amount"`
		}
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatal(err)
		}
		if got.Amount.Value.String() != want {
			t.Errorf("amount %s sent as %s, want %s", in, got.Amount.Value, want)
		}
	}
}

// The payment still charges the recurring gross only: a one-time fee on the cart is not added (it
// is gap-008-onetime-fee-payment: either the first payment or a payment of its own).
func TestAuthorizeCommandChargesTheRecurringGrossOnly(t *testing.T) {
	cart := `{"totalPriceAmount":24.2,"cartTotalPrice":[{"priceType":"recurring","amount":24.2},{"priceType":"oneTime","amount":60.5}]}`
	cmd, _ := authorizeCommand(t, inventoryStep(cart, nil))
	if v := cmd["amount"].(map[string]any)["value"]; v != 24.2 {
		t.Errorf("amount = %v, want the recurring gross 24.2", v)
	}
}
