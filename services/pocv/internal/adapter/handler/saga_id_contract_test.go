package handler

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"tmf/pkg/contract"
	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
	"tmf/services/pocv/internal/core/ports"
	"tmf/services/pocv/internal/usecase"
)

// memSagaRepo is a minimal in-memory SagaRepository for the contract test.
type memSagaRepo struct {
	byID    map[string]*domain.SagaInstance
	aliases map[string]string
}

func newMemSagaRepo() *memSagaRepo {
	return &memSagaRepo{byID: map[string]*domain.SagaInstance{}, aliases: map[string]string{}}
}

func (r *memSagaRepo) GetActiveByCartID(_ context.Context, cartID string) (*domain.SagaInstance, error) {
	for _, s := range r.byID {
		if s.CartID == cartID && !s.Status.IsTerminal() {
			return s, nil
		}
	}
	return nil, nil
}

func (r *memSagaRepo) GetCompletedByCartID(_ context.Context, cartID string) (*domain.SagaInstance, error) {
	for _, s := range r.byID {
		if s.CartID == cartID && s.Status == domain.SagaStatusCompleted {
			return s, nil
		}
	}
	return nil, nil
}

func (r *memSagaRepo) CreateAlias(_ context.Context, aliasID, sagaID string) error {
	r.aliases[aliasID] = sagaID
	return nil
}

func (r *memSagaRepo) GetByAlias(_ context.Context, aliasID string) (*domain.SagaInstance, error) {
	return r.byID[r.aliases[aliasID]], nil
}

func (r *memSagaRepo) Create(_ context.Context, s *domain.SagaInstance, _ []domain.OutboxEvent) error {
	r.byID[s.ID] = s
	return nil
}

func (r *memSagaRepo) Get(_ context.Context, id string) (*domain.SagaInstance, error) {
	return r.byID[id], nil
}

func (r *memSagaRepo) GetForUpdate(ctx context.Context, id string) (*domain.SagaInstance, error) {
	return r.Get(ctx, id)
}

func (r *memSagaRepo) ListStalePendingIDs(context.Context, []domain.SagaStatus, time.Time, int) ([]string, error) {
	return nil, nil
}

func (r *memSagaRepo) ListHeld(context.Context, string, int) ([]*domain.SagaInstance, error) {
	return nil, nil
}

// noTx is a TransactionManager for the in-memory repository: no real transaction to open.
type noTx struct{}

func (noTx) Run(ctx context.Context, fn func(context.Context) error) error { return fn(ctx) }

func (r *memSagaRepo) Update(_ context.Context, s *domain.SagaInstance, _ []domain.OutboxEvent) error {
	r.byID[s.ID] = s
	return nil
}

type stubCartClient struct{}

func (stubCartClient) GetCart(context.Context, string) (map[string]any, error) {
	return map[string]any{"items": []any{}, "totalPriceAmount": float64(10)}, nil
}

// TestSagaIDRoundTrip_BFFPayloads guards GAP-001: the saga id the BFF puts in
// the checkout command (key "sagaId") must be the id POCV stores, and the BFF
// status query (key "sagaId") must resolve it. The JSON literals below are the
// exact shapes produced by the BFF Checkout and GetSagaStatus handlers.
func TestSagaIDRoundTrip_BFFPayloads(t *testing.T) {
	const sagaID = "5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a11"
	repo := newMemSagaRepo()
	uc := usecase.NewSagaUseCase(repo, noTx{}, stubCartClient{})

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

// queryStatus performs the BFF status query against the real RPC handler and
// returns the saga reply (nil when POCV answered "saga not found").
func queryStatus(t *testing.T, uc ports.SagaUseCase, id string) *domain.SagaInstance {
	t.Helper()
	var reply any
	pub := &mockPublisher{publishToQueue: func(_ context.Context, _, _ string, body any) error {
		reply = body
		return nil
	}}
	rpc := NewRPCHandler(uc, pub, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "reply")
	if err := rpc.HandleGetSaga(ctx, []byte(`{"sagaId":"`+id+`"}`)); err != nil {
		t.Fatalf("HandleGetSaga: %v", err)
	}
	saga, _ := reply.(*domain.SagaInstance)
	return saga
}

func submit(t *testing.T, uc ports.SagaUseCase, cartID, sagaID string) {
	t.Helper()
	cmd := RabbitMQHandler{useCase: uc}
	payload := `{"cartId":"` + cartID + `","sagaId":"` + sagaID + `","paymentMethodToken":"tok_mock_visa_4242"}`
	if err := cmd.HandleSubmitOrder(context.Background(), []byte(payload)); err != nil {
		t.Fatalf("HandleSubmitOrder: %v", err)
	}
}

// TestRepeatCheckout_ActiveSaga guards the double submit: a second checkout on
// a cart with a running saga gets its own BFF id, and that id must resolve to
// the saga that is actually running.
func TestRepeatCheckout_ActiveSaga(t *testing.T) {
	const first, second = "5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a11", "0c1d2e3f-6a53-4c8e-9f55-0e0b3a8e7a22"
	repo := newMemSagaRepo()
	uc := usecase.NewSagaUseCase(repo, noTx{}, stubCartClient{})

	submit(t, uc, "cart-1", first)
	submit(t, uc, "cart-1", second)

	if len(repo.byID) != 1 {
		t.Fatalf("expected a single saga for the cart, got %d", len(repo.byID))
	}
	for _, id := range []string{first, second} {
		saga := queryStatus(t, uc, id)
		if saga == nil || saga.ID != first {
			t.Errorf("id %s must resolve to the running saga %s, got %v", id, first, saga)
		}
	}
}

// TestRepeatCheckout_AfterTerminalSaga: a finished saga no longer holds the
// cart, so a new checkout starts a new saga under its own id.
func TestRepeatCheckout_AfterTerminalSaga(t *testing.T) {
	const first, second = "5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a11", "0c1d2e3f-6a53-4c8e-9f55-0e0b3a8e7a22"
	repo := newMemSagaRepo()
	uc := usecase.NewSagaUseCase(repo, noTx{}, stubCartClient{})

	submit(t, uc, "cart-1", first)
	repo.byID[first].Status = domain.SagaStatusFailed
	submit(t, uc, "cart-1", second)

	if len(repo.byID) != 2 {
		t.Fatalf("expected a new saga after the terminal one, got %d sagas", len(repo.byID))
	}
	if saga := queryStatus(t, uc, second); saga == nil || saga.ID != second || saga.Status != domain.SagaStatusInProgress {
		t.Errorf("second id must resolve to its own running saga, got %v", saga)
	}
	if saga := queryStatus(t, uc, first); saga == nil || saga.Status != domain.SagaStatusFailed {
		t.Errorf("first id must still resolve to the failed saga, got %v", saga)
	}
}

func TestQueryUnknownSaga_RepliesNotFound(t *testing.T) {
	uc := usecase.NewSagaUseCase(newMemSagaRepo(), noTx{}, stubCartClient{})
	if saga := queryStatus(t, uc, "5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a99"); saga != nil {
		t.Errorf("expected a not-found error reply, got saga %v", saga)
	}
}

// completedSagaFixture (testdata/contracts/saga, read with pkg/contract) is the body GET /api/orders/saga/{id} returns for a
// completed saga. The BFF forwards the POCV reply unchanged and the UI types
// (features/ordering/types.ts) are checked against the same file, so a change
// to the response must change it here, in the BFF test and in the UI test.
const completedSagaFixture = "saga/reply.pocv.saga.status.completed.json"

// TestSagaStatusContract_CompletedSagaReturnsOrderID drives a saga to COMPLETED
// through the real handlers (checkout command, payment reply, Order Management
// reply) and compares the query.pocv.saga.get reply with the shared fixture:
// it must carry the order id the UI redirects to.
func TestSagaStatusContract_CompletedSagaReturnsOrderID(t *testing.T) {
	raw := contract.Fixture(t, completedSagaFixture)
	var want map[string]any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	sagaID, orderID := want["id"].(string), want["orderId"].(string)

	repo := newMemSagaRepo()
	uc := usecase.NewSagaUseCase(repo, noTx{}, stubCartClient{})
	h := NewRabbitMQHandler(uc, &mockPublisher{})
	ctx := context.Background()

	submit(t, uc, want["cartId"].(string), sagaID)
	for _, st := range []struct {
		name string
		run  func() error
	}{
		{"inventory reserved", func() error { return h.HandleInventoryReserved(ctx, []byte(`{"orderId":"`+sagaID+`"}`)) }},
		{"payment authorized", func() error { return h.HandlePaymentAuthorized(ctx, []byte(`{"sagaId":"`+sagaID+`"}`)) }},
		{"order created", func() error {
			return h.HandleOrderCreated(ctx, []byte(`{"sagaId":"`+sagaID+`","orderId":"`+orderID+`"}`))
		}},
	} {
		if err := st.run(); err != nil {
			t.Fatalf("%s: %v", st.name, err)
		}
	}
	// Timestamps are the only values the flow cannot fix, and the cart snapshot carries the
	// total the payment step needs, which the shared fixture (also asserted by the BFF and the UI)
	// leaves out.
	saga := repo.byID[sagaID]
	saga.Payload = []byte(`{"items":[]}`)
	saga.CreatedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	saga.UpdatedAt = time.Date(2026, 1, 1, 0, 5, 0, 0, time.UTC)

	reply := queryStatus(t, uc, sagaID)
	if reply == nil {
		t.Fatal("POCV answered saga not found")
	}
	b, _ := json.Marshal(reply)
	contract.AssertSameShape(t, completedSagaFixture, b)
	var got map[string]any
	_ = json.Unmarshal(b, &got)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("saga reply does not match %s\n got: %s\nwant: %s", completedSagaFixture, b, raw)
	}
}

// A saga that has not completed has no order yet: the field is omitted.
func TestSagaStatusContract_RunningSagaHasNoOrderID(t *testing.T) {
	uc := usecase.NewSagaUseCase(newMemSagaRepo(), noTx{}, stubCartClient{})
	const sagaID = "5b9f0d0e-6a53-4c8e-9f55-0e0b3a8e7a11"
	submit(t, uc, "cart-1", sagaID)
	b, _ := json.Marshal(queryStatus(t, uc, sagaID))
	// One fixture pins both replies: orderId is the key the running saga leaves out, and the cart
	// snapshot it carries has the total the fixture's empty-cart payload does not.
	contract.AssertSameShapeOptional(t, completedSagaFixture, b, "orderId", "payload.totalPriceAmount")
	var got map[string]any
	_ = json.Unmarshal(b, &got)
	if _, ok := got["orderId"]; ok {
		t.Errorf("running saga must not report an orderId: %s", b)
	}
}
