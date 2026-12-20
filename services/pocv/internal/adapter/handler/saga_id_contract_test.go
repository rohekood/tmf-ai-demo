package handler

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
	"tmf/services/pocv/internal/usecase"
)

// memSagaRepo is a minimal in-memory SagaRepository for the contract test.
type memSagaRepo struct{ byID map[string]*domain.SagaInstance }

func (r *memSagaRepo) GetByCartID(_ context.Context, cartID string) (*domain.SagaInstance, error) {
	for _, s := range r.byID {
		if s.CartID == cartID {
			return s, nil
		}
	}
	return nil, nil
}

func (r *memSagaRepo) Create(_ context.Context, s *domain.SagaInstance, _ []domain.OutboxEvent) error {
	r.byID[s.ID] = s
	return nil
}

func (r *memSagaRepo) Get(_ context.Context, id string) (*domain.SagaInstance, error) {
	return r.byID[id], nil
}

func (r *memSagaRepo) Update(_ context.Context, s *domain.SagaInstance, _ []domain.OutboxEvent) error {
	r.byID[s.ID] = s
	return nil
}

type stubCartClient struct{}

func (stubCartClient) GetCart(context.Context, string) (map[string]any, error) {
	return map[string]any{"items": []any{}}, nil
}

// TestSagaIDRoundTrip_BFFPayloads guards GAP-001: the saga id the BFF puts in
// the checkout command (key "sagaId") must be the id POCV stores, and the BFF
// status query (key "sagaId") must resolve it. The JSON literals below are the
// exact shapes produced by the BFF Checkout and GetSagaStatus handlers.
func TestSagaIDRoundTrip_BFFPayloads(t *testing.T) {
	const sagaID = "5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a11"
	repo := &memSagaRepo{byID: map[string]*domain.SagaInstance{}}
	uc := usecase.NewSagaUseCase(repo, stubCartClient{})

	cmd := RabbitMQHandler{useCase: uc}
	submit := `{"cartId":"cart-1","customerId":"cust-1","sagaId":"` + sagaID + `"}`
	if err := cmd.HandleSubmitOrder(context.Background(), []byte(submit)); err != nil {
		t.Fatalf("HandleSubmitOrder: %v", err)
	}
	if _, ok := repo.byID[sagaID]; !ok {
		t.Fatalf("POCV did not store the saga under the BFF-issued id; stored: %v", repo.byID)
	}

	var reply any
	pub := &mockPublisher{publishToQueue: func(_ context.Context, _, _ string, body any) error {
		reply = body
		return nil
	}}
	rpc := NewRPCHandler(uc, pub, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "reply")
	if err := rpc.HandleGetSaga(ctx, []byte(`{"sagaId":"`+sagaID+`"}`)); err != nil {
		t.Fatalf("HandleGetSaga: %v", err)
	}
	saga, ok := reply.(*domain.SagaInstance)
	if !ok {
		t.Fatalf("expected the saga as reply, got %T: %v", reply, reply)
	}
	b, _ := json.Marshal(saga)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	if out["id"] != sagaID || out["cartId"] != "cart-1" {
		t.Errorf("unexpected saga reply: %s", b)
	}
}
