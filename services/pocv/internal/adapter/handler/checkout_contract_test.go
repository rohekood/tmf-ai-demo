package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"

	"tmf/pkg/contract"
	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
	"tmf/services/pocv/internal/usecase"
)

// The POCV (consumer) half of the BFF -> POCV saga contracts. The BFF's half is
// services/self-service/bff/internal/transport/http/saga_contract_test.go; both read the fixtures
// in testdata/contracts/saga, so a field renamed on one side fails the other side's test.

// strictDecode decodes the fixture into v and fails on a key v does not know: POCV owns every
// key of cmd.order.checkout.submit, so a key the BFF starts sending that POCV ignores is drift.
func strictDecode(t *testing.T, raw []byte, v any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		t.Fatalf("POCV does not understand the contract: %v", err)
	}
}

func TestCheckoutSubmitContract_ConsumerUnderstandsEveryKey(t *testing.T) {
	for _, name := range []string{"saga/cmd.order.checkout.submit.json", "saga/cmd.order.checkout.submit.referred.json"} {
		var cmd domain.SubmitOrderCommand
		strictDecode(t, contract.Fixture(t, name), &cmd)
		if cmd.SagaID == "" || cmd.CartID == "" || cmd.CustomerID == "" || cmd.PaymentMethodToken == "" {
			t.Errorf("%s: a key was not read: %+v", name, cmd)
		}
	}
}

func TestCheckoutSubmitContract_StartsTheSagaUnderTheIssuedID(t *testing.T) {
	var want domain.SubmitOrderCommand
	strictDecode(t, contract.Fixture(t, "saga/cmd.order.checkout.submit.json"), &want)

	repo := newMemSagaRepo()
	h := RabbitMQHandler{useCase: usecase.NewSagaUseCase(repo, noTx{}, stubCartClient{})}
	if err := h.HandleSubmitOrder(context.Background(), contract.Fixture(t, "saga/cmd.order.checkout.submit.json")); err != nil {
		t.Fatal(err)
	}
	saga := repo.byID[want.SagaID]
	if saga == nil {
		t.Fatalf("no saga under the BFF's id %s: %v", want.SagaID, repo.byID)
	}
	if saga.CartID != want.CartID || saga.PaymentMethodToken != want.PaymentMethodToken || saga.Status != domain.SagaStatusInProgress {
		t.Errorf("saga = %+v, want cart %s, the token, IN_PROGRESS", saga, want.CartID)
	}
	if strings.Contains(string(saga.Payload), "creditReferral") {
		t.Errorf("an approved checkout must not carry a referral: %s", saga.Payload)
	}
}

func TestCheckoutSubmitContract_ReferralHoldsTheOrder(t *testing.T) {
	var want domain.SubmitOrderCommand
	raw := contract.Fixture(t, "saga/cmd.order.checkout.submit.referred.json")
	strictDecode(t, raw, &want)

	repo := newMemSagaRepo()
	h := RabbitMQHandler{useCase: usecase.NewSagaUseCase(repo, noTx{}, stubCartClient{})}
	if err := h.HandleSubmitOrder(context.Background(), raw); err != nil {
		t.Fatal(err)
	}
	saga := repo.byID[want.SagaID]
	if saga == nil || saga.CurrentStep != domain.StepOrderHold {
		t.Fatalf("saga = %+v, want one waiting at ORDER_HOLD", saga)
	}
	if !strings.Contains(string(saga.Payload), `"reasons":["ARREARS"]`) {
		t.Errorf("the referral's reasons were lost: %s", saga.Payload)
	}
}

func TestSagaGetContract_QueryResolvesTheIssuedID(t *testing.T) {
	var q struct {
		SagaID string `json:"sagaId"`
	}
	strictDecode(t, contract.Fixture(t, "saga/query.pocv.saga.get.json"), &q)

	repo := newMemSagaRepo()
	uc := usecase.NewSagaUseCase(repo, noTx{}, stubCartClient{})
	submit(t, uc, "cart-1", q.SagaID)

	var reply any
	pub := &mockPublisher{publishToQueue: func(_ context.Context, _, _ string, body any) error {
		reply = body
		return nil
	}}
	rpc := NewRPCHandler(uc, pub, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "reply")
	if err := rpc.HandleGetSaga(ctx, contract.Fixture(t, "saga/query.pocv.saga.get.json")); err != nil {
		t.Fatal(err)
	}
	if saga, ok := reply.(*domain.SagaInstance); !ok || saga.ID != q.SagaID {
		t.Errorf("reply = %v, want the saga %s", reply, q.SagaID)
	}
}
