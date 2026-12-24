package handler

import (
	"context"
	"encoding/json"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/contract"
)

// The replies a provider written to docs/interfaces/inventory.json sends (evt.inventory.resource.
// reserved carries orderId, evt.inventory.resource.released sagaId) must reach pocv's use case
// under that saga id: a consumer that reads another field would drop every real provider's reply.
func TestInventoryRepliesInTheContractShapeAreConsumed(t *testing.T) {
	for _, tc := range []struct {
		topic  string
		handle func(*RabbitMQHandler, []byte) error
		use    func(m *mockSagaUseCase, got *string)
	}{
		{rabbitmq.EvtInventoryResourceReserved,
			func(h *RabbitMQHandler, p []byte) error { return h.HandleInventoryReserved(context.Background(), p) },
			func(m *mockSagaUseCase, got *string) {
				m.handleInventoryReserved = func(_ context.Context, id string) error { *got = id; return nil }
			}},
		{rabbitmq.EvtInventoryResourceReleased,
			func(h *RabbitMQHandler, p []byte) error { return h.HandleInventoryReleased(context.Background(), p) },
			func(m *mockSagaUseCase, got *string) {
				m.handleInventoryReleased = func(_ context.Context, id string) error { *got = id; return nil }
			}},
	} {
		spec, err := contract.Load("inventory.json", tc.topic, "payload")
		if err != nil {
			t.Fatal(err)
		}
		// Every documented field carries the saga id (the contract has only the one field).
		body := map[string]any{}
		for field := range spec.(map[string]any) {
			body[field] = "saga-from-contract"
		}
		payload, _ := json.Marshal(body)
		if err := contract.Validate(spec, payload); err != nil {
			t.Fatalf("%s: example payload %s does not match the contract: %v", tc.topic, payload, err)
		}

		var got string
		uc := &mockSagaUseCase{}
		tc.use(uc, &got)
		if err := tc.handle(NewRabbitMQHandler(uc, nil), payload); err != nil {
			t.Fatalf("%s: %v", tc.topic, err)
		}
		if got != "saga-from-contract" {
			t.Errorf("%s: use case got saga id %q from %s, want it read from the contract's field", tc.topic, got, payload)
		}
	}
}
