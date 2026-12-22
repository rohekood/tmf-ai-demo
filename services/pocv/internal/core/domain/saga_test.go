package domain

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestSagaInstance_TableName(t *testing.T) {
	s := SagaInstance{}
	if s.TableName() != "saga_instances" {
		t.Errorf("expected saga_instances, got %s", s.TableName())
	}
}

func TestOutboxEvent_TableName(t *testing.T) {
	o := OutboxEvent{}
	if o.TableName() != "outbox_events" {
		t.Errorf("expected outbox_events, got %s", o.TableName())
	}
}

func TestSagaStatus_IsTerminal(t *testing.T) {
	cases := map[SagaStatus]bool{
		SagaStatusPending:      false,
		SagaStatusInProgress:   false,
		SagaStatusCompensating: false,
		SagaStatusCompleted:    true,
		SagaStatusFailed:       true,
		SagaStatusTimedOut:     true,
	}
	for st, want := range cases {
		if got := st.IsTerminal(); got != want {
			t.Errorf("%s.IsTerminal() = %v, want %v", st, got, want)
		}
	}
}

func TestSagaStatus_IsPending(t *testing.T) {
	cases := map[SagaStatus]bool{
		SagaStatusPending:      true,
		SagaStatusInProgress:   true,
		SagaStatusCompensating: false,
		SagaStatusCompleted:    false,
		SagaStatusFailed:       false,
		SagaStatusTimedOut:     false,
	}
	for st, want := range cases {
		if got := st.IsPending(); got != want {
			t.Errorf("%s.IsPending() = %v, want %v", st, got, want)
		}
	}
	if got := MonitoredStatuses(); len(got) != 3 || got[2] != SagaStatusCompensating || !got[0].IsPending() || !got[1].IsPending() {
		t.Errorf("MonitoredStatuses() = %v, want the pending states and COMPENSATING", got)
	}
	if got := PendingStatuses(); len(got) != 2 || !got[0].IsPending() || !got[1].IsPending() {
		t.Errorf("PendingStatuses() = %v, want the two pending states", got)
	}
}

// The JSON encoding of the domain types is part of the saga query contract and of the outbox
// payload; it is independent of how the types are persisted.
func TestSagaInstance_JSONEncoding(t *testing.T) {
	customer, order := "cust", "ord"
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	s := SagaInstance{ID: "s", CartID: "c", CustomerID: &customer, OrderID: &order, UserID: "hidden",
		CurrentStep: StepPayment, Status: SagaStatusCompleted, Payload: []byte(`{"a":1}`), History: []byte(`[]`),
		CompensationAttempts: 2, CreatedAt: ts, UpdatedAt: ts}
	got, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"id":"s","cartId":"c","customerId":"cust","orderId":"ord","currentStep":"PAYMENT","status":"COMPLETED","payload":{"a":1},"history":[],"createdAt":"2026-01-02T03:04:05Z","updatedAt":"2026-01-02T03:04:05Z"}`
	if string(got) != want {
		t.Errorf("saga JSON\n got %s\nwant %s", got, want)
	}
	bare, _ := json.Marshal(SagaInstance{})
	if !strings.Contains(string(bare), `"customerId":null`) || strings.Contains(string(bare), "orderId") {
		t.Errorf("nil customer must encode null and nil order be omitted: %s", bare)
	}
}

func TestOutboxEvent_JSONEncoding(t *testing.T) {
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	processed := ts.Add(time.Second)
	got, _ := json.Marshal(OutboxEvent{ID: "e", Topic: "t", Payload: []byte(`{}`), Headers: []byte(`{}`), Status: "PENDING", CreatedAt: ts, ProcessedAt: &processed})
	// []byte fields encode as base64 strings.
	want := `{"id":"e","topic":"t","payload":"e30=","headers":"e30=","status":"PENDING","createdAt":"2026-01-02T03:04:05Z","processedAt":"2026-01-02T03:04:06Z"}`
	if string(got) != want {
		t.Errorf("outbox JSON\n got %s\nwant %s", got, want)
	}
	if bare, _ := json.Marshal(OutboxEvent{}); strings.Contains(string(bare), "processedAt") {
		t.Errorf("nil processedAt must be omitted: %s", bare)
	}
}
