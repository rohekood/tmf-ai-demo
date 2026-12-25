package usecase

import (
	"context"
	"encoding/json"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
)

// failureReasonRepo returns saga from Get and records what Update stored.
func failureReasonRepo(saga *domain.SagaInstance) (*mockSagaRepository, *[]domain.OutboxEvent) {
	var events []domain.OutboxEvent
	repo := &mockSagaRepository{
		get: func(context.Context, string) (*domain.SagaInstance, error) { return saga, nil },
		update: func(_ context.Context, s *domain.SagaInstance, ev []domain.OutboxEvent) error {
			_ = s
			events = ev
			return nil
		},
	}
	return repo, &events
}

func statusEventReason(t *testing.T, events []domain.OutboxEvent) (string, bool) {
	t.Helper()
	for _, e := range events {
		if e.Topic != rabbitmq.EvtOrderSagaStatusChanged {
			continue
		}
		var p map[string]any
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatal(err)
		}
		r, ok := p["reason"].(string)
		return r, ok
	}
	t.Fatal("no status event")
	return "", false
}

func TestInventoryFailedRecordsReason(t *testing.T) {
	saga := &domain.SagaInstance{ID: "s1", Status: domain.SagaStatusInProgress, CurrentStep: domain.StepInventory}
	repo, events := failureReasonRepo(saga)
	if err := NewSagaUseCase(repo, repo, nil).HandleInventoryFailed(context.Background(), "s1"); err != nil {
		t.Fatal(err)
	}
	if got := saga.FailureReason(); got != domain.FailureInventoryUnavailable {
		t.Errorf("failureReason = %q, want %q", got, domain.FailureInventoryUnavailable)
	}
	if r, _ := statusEventReason(t, *events); r != domain.FailureInventoryUnavailable {
		t.Errorf("status event reason = %q", r)
	}
}

func TestPaymentDeclinedRecordsReasonAndFailedEventCarriesIt(t *testing.T) {
	saga := &domain.SagaInstance{ID: "s1", Status: domain.SagaStatusInProgress, CurrentStep: domain.StepPayment}
	repo, events := failureReasonRepo(saga)
	uc := NewSagaUseCase(repo, repo, nil)
	if err := uc.HandlePaymentDeclined(context.Background(), "s1", ""); err != nil {
		t.Fatal(err)
	}
	if saga.Status != domain.SagaStatusCompensating {
		t.Fatalf("status = %s", saga.Status)
	}
	// COMPENSATING is not terminal: its event names no reason yet.
	if _, ok := statusEventReason(t, *events); ok {
		t.Error("COMPENSATING event must not carry a reason")
	}
	if err := uc.HandleInventoryReleased(context.Background(), "s1"); err != nil {
		t.Fatal(err)
	}
	if got := saga.FailureReason(); got != domain.FailurePaymentFailed {
		t.Errorf("failureReason = %q, want %q", got, domain.FailurePaymentFailed)
	}
	if r, _ := statusEventReason(t, *events); r != domain.FailurePaymentFailed {
		t.Errorf("FAILED event reason = %q", r)
	}
}

func TestInventoryReleasedWithoutReasonOmitsIt(t *testing.T) {
	saga := &domain.SagaInstance{ID: "s1", Status: domain.SagaStatusCompensating}
	repo, events := failureReasonRepo(saga)
	if err := NewSagaUseCase(repo, repo, nil).HandleInventoryReleased(context.Background(), "s1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := statusEventReason(t, *events); ok {
		t.Error("no history reason: the event must carry none")
	}
}

// statusEventDetail is the detail object of the first saga status event.
func statusEventDetail(t *testing.T, events []domain.OutboxEvent) map[string]any {
	t.Helper()
	for _, e := range events {
		if e.Topic != rabbitmq.EvtOrderSagaStatusChanged {
			continue
		}
		var p map[string]any
		if err := json.Unmarshal(e.Payload, &p); err != nil {
			t.Fatal(err)
		}
		d, _ := p["detail"].(map[string]any)
		return d
	}
	t.Fatal("no status event")
	return nil
}

func TestPaymentDeclinedRecordsTheDeclineReasonAndTheFailedEventCarriesIt(t *testing.T) {
	cases := map[string]struct {
		reason string
		want   string
	}{
		"threshold": {"AmountAboveThreshold", "AmountAboveThreshold"},
		"missing":   {"BillingAccountNotFound", "BillingAccountNotFound"},
		"empty":     {"", ""},
		"free text": {"account acct-42 is above 1000", ""},
		"padded":    {" InvalidAmount ", "InvalidAmount"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			saga := &domain.SagaInstance{ID: "s1", Status: domain.SagaStatusInProgress, CurrentStep: domain.StepPayment}
			repo, events := failureReasonRepo(saga)
			uc := NewSagaUseCase(repo, repo, nil)
			if err := uc.HandlePaymentDeclined(context.Background(), "s1", tc.reason); err != nil {
				t.Fatal(err)
			}
			if err := uc.HandleInventoryReleased(context.Background(), "s1"); err != nil {
				t.Fatal(err)
			}
			// failureReason stays the stable PAYMENT_FAILED whatever the provider said.
			if got := saga.FailureReason(); got != domain.FailurePaymentFailed {
				t.Errorf("failureReason = %q", got)
			}
			if got := saga.DeclineReason(); got != tc.want {
				t.Errorf("declineReason = %q, want %q", got, tc.want)
			}
			if r, _ := statusEventReason(t, *events); r != domain.FailurePaymentFailed {
				t.Errorf("FAILED event reason = %q", r)
			}
			d := statusEventDetail(t, *events)
			if tc.want == "" && d != nil || tc.want != "" && d["declineReason"] != tc.want {
				t.Errorf("FAILED event detail = %v, want declineReason %q", d, tc.want)
			}
		})
	}
}
