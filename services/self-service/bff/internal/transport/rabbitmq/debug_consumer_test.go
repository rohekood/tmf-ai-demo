package rabbitmq

import (
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// MockBroadcaster for testing
type MockBroadcaster struct {
	LastMsg any
	MsgChan chan any
}

func (m *MockBroadcaster) Active() bool { return true }

func (m *MockBroadcaster) Broadcast(msg any) {
	m.LastMsg = msg
	if m.MsgChan != nil {
		m.MsgChan <- msg
	}
}

// startHandleMessages runs dc.handleMessages over msgs and, in t.Cleanup, closes
// msgs and waits for the loop to return, so no goroutine outlives the test. The
// already-closed NotifyClose channel makes the loop return at once with the
// "no reason" error instead of waiting on the package-level closeReasonWait,
// which other tests rewrite.
func startHandleMessages(t *testing.T, dc *DebugConsumer, msgs chan amqp.Delivery) {
	t.Helper()
	closed := make(chan *amqp.Error)
	close(closed)
	done := make(chan struct{})
	go func() {
		_ = dc.handleMessages(nil, msgs, closed)
		close(done)
	}()
	t.Cleanup(func() {
		close(msgs)
		<-done
	})
}

func TestDebugConsumer_HandleMessages(t *testing.T) {
	mockBroadcaster := &MockBroadcaster{
		MsgChan: make(chan any, 1),
	}

	// We don't need a real Client for this test as we only test handleMessages logic
	consumer := &DebugConsumer{
		broadcaster: mockBroadcaster,
	}

	msgs := make(chan amqp.Delivery, 1)

	// Run handleMessages in a goroutine
	startHandleMessages(t, consumer, msgs)

	// Send a test message
	timestamp := time.Now()
	body := []byte(`{"foo":"bar"}`)
	msgs <- amqp.Delivery{
		MessageId:     "msg-1",
		CorrelationId: "corr-1",
		RoutingKey:    "cmd.customer.create",
		Exchange:      "tmf.customer",
		Body:          body,
		ReplyTo:       "reply-queue",
		Timestamp:     timestamp,
	}

	select {
	case receivedFunc := <-mockBroadcaster.MsgChan:
		// receivedFunc is interface{}, assert to DebugMessage
		debugMsg, ok := receivedFunc.(DebugMessage)
		if !ok {
			t.Fatalf("Expected DebugMessage, got %T", receivedFunc)
		}

		if debugMsg.ID == "" {
			t.Error("Expected ID to be set")
		}
		if debugMsg.Type != "command" {
			t.Errorf("Expected Type 'command', got %s", debugMsg.Type)
		}
		if debugMsg.Service != "customer" {
			t.Errorf("Expected Service 'customer', got %s", debugMsg.Service)
		}
		if debugMsg.Topic != "cmd.customer.create" {
			t.Errorf("Expected Topic 'cmd.customer.create', got %s", debugMsg.Topic)
		}

		if string(debugMsg.Payload) != `{"foo":"bar"}` {
			t.Errorf("Expected payload {\"foo\":\"bar\"}, got %s", debugMsg.Payload)
		}

	case <-time.After(100 * time.Millisecond):
		t.Error("Timeout waiting for broadcast")
	}

}

func TestDebugConsumer_HandleMessages_Raw(t *testing.T) {
	mockBroadcaster := &MockBroadcaster{
		MsgChan: make(chan any, 1),
	}
	consumer := &DebugConsumer{
		broadcaster: mockBroadcaster,
	}

	msgs := make(chan amqp.Delivery, 1)
	startHandleMessages(t, consumer, msgs)

	// Send invalid JSON
	msgs <- amqp.Delivery{
		RoutingKey: "evt.something",
		Body:       []byte(`invalid-json`),
	}

	select {
	case receivedFunc := <-mockBroadcaster.MsgChan:
		debugMsg := receivedFunc.(DebugMessage)

		// Should have "raw" payload
		if string(debugMsg.Payload) != `{"raw":"invalid-json"}` {
			t.Errorf("Expected raw payload, got %s", debugMsg.Payload)
		}

	case <-time.After(100 * time.Millisecond):
		t.Error("Timeout waiting for broadcast")
	}
}

func TestDebugConsumer_HandleMessages_OrderingExchanges(t *testing.T) {
	tests := []struct {
		name            string
		exchange        string
		routingKey      string
		expectedService string
		expectedType    string
	}{
		{
			name:            "qualification command on ex.domain.market",
			exchange:        "ex.domain.market",
			routingKey:      "cmd.qual.eligibility.check",
			expectedService: "ordering",
			expectedType:    "command",
		},
		{
			name:            "qualification event on ex.domain.market",
			exchange:        "ex.domain.market",
			routingKey:      "evt.qual.checked",
			expectedService: "ordering",
			expectedType:    "event",
		},
		{
			name:            "cart command on ex.domain.commerce",
			exchange:        "ex.domain.commerce",
			routingKey:      "cmd.cart.item.add",
			expectedService: "ordering",
			expectedType:    "command",
		},
		{
			name:            "cart event on ex.domain.commerce",
			exchange:        "ex.domain.commerce",
			routingKey:      "evt.cart.session.updated",
			expectedService: "ordering",
			expectedType:    "event",
		},
		{
			name:            "order command on ex.domain.order",
			exchange:        "ex.domain.order",
			routingKey:      "cmd.order.checkout.submit",
			expectedService: "ordering",
			expectedType:    "command",
		},
		{
			name:            "saga query on ex.domain.order",
			exchange:        "ex.domain.order",
			routingKey:      "query.pocv.saga.get",
			expectedService: "ordering",
			expectedType:    "query",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockBroadcaster := &MockBroadcaster{
				MsgChan: make(chan any, 1),
			}
			consumer := &DebugConsumer{
				broadcaster: mockBroadcaster,
			}

			msgs := make(chan amqp.Delivery, 1)
			startHandleMessages(t, consumer, msgs)

			msgs <- amqp.Delivery{
				MessageId:  "msg-order",
				Exchange:   tc.exchange,
				RoutingKey: tc.routingKey,
				Body:       []byte(`{"sagaId":"abc123"}`),
			}

			select {
			case received := <-mockBroadcaster.MsgChan:
				debugMsg, ok := received.(DebugMessage)
				if !ok {
					t.Fatalf("Expected DebugMessage, got %T", received)
				}
				if debugMsg.Service != tc.expectedService {
					t.Errorf("Expected Service %q, got %q", tc.expectedService, debugMsg.Service)
				}
				if debugMsg.Type != tc.expectedType {
					t.Errorf("Expected Type %q, got %q", tc.expectedType, debugMsg.Type)
				}
				if debugMsg.Topic != tc.routingKey {
					t.Errorf("Expected Topic %q, got %q", tc.routingKey, debugMsg.Topic)
				}
			case <-time.After(100 * time.Millisecond):
				t.Error("Timeout waiting for broadcast")
			}

		})
	}
}

func TestDebugConsumer_SubscribedExchanges(t *testing.T) {
	// This test ensures ordering exchanges are present so a regression in
	// StartSubscribing bindings is caught without a live broker.
	required := []string{
		"ex.domain.market",
		"ex.domain.commerce",
		"ex.domain.order",
	}

	exchangeSet := make(map[string]bool, len(debugExchanges))
	for _, e := range debugExchanges {
		exchangeSet[e] = true
	}

	for _, e := range required {
		if !exchangeSet[e] {
			t.Errorf("expected exchange %q to be in debugExchanges", e)
		}
	}
}

func TestDebugConsumer_NewDebugConsumer(t *testing.T) {
	mockBroadcaster := &MockBroadcaster{}
	consumer := NewDebugConsumer(nil, mockBroadcaster)
	if consumer == nil {
		t.Errorf("Expected NewDebugConsumer to return a valid instance")
	}
}
