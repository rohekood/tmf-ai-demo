package domain

import (
	"testing"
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
