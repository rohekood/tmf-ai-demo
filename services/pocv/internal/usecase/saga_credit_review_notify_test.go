package usecase

import (
	"context"
	"testing"

	"tmf/services/pocv/internal/core/domain"
)

// An operator must learn that an order waits for them: the held reply logs one WARN record an alert
// can match by its message, with the order id, the customer and the referral reasons.
func TestHandleOrderHeld_NotifiesTheOperatorWithAMatchableLogLine(t *testing.T) {
	saga := heldSaga(domain.StepOrderHold)
	saga.CustomerID = ptr("cust-9")
	saga.Payload = []byte(`{"items":[],"creditReferral":{"reasons":["ARREARS_LIMIT_EXCEEDED","THIN_FILE"]}}`)
	logs := captureLogs(t)
	repo, _, _ := reviewRepo(saga)

	if err := NewSagaUseCase(repo, repo, nil).HandleOrderHeld(context.Background(), "saga-1", heldOrderID); err != nil {
		t.Fatal(err)
	}

	var found []map[string]any
	for _, r := range logs() {
		if r["msg"] == domain.OperatorReviewLogMessage {
			found = append(found, r)
		}
	}
	if len(found) != 1 {
		t.Fatalf("records = %v, want one %q", logs(), domain.OperatorReviewLogMessage)
	}
	r := found[0]
	reasons, _ := r["reasons"].([]any)
	if r["level"] != "WARN" || r["orderId"] != heldOrderID || r["customerId"] != "cust-9" || r["sagaId"] != "saga-1" ||
		len(reasons) != 2 || reasons[0] != "ARREARS_LIMIT_EXCEEDED" {
		t.Errorf("record = %v", r)
	}
}

// The checkout leaves the saga's customer column empty: the customer is the cart snapshot's.
func TestHandleOrderHeld_NotificationNamesTheCustomerOfTheCartSnapshot(t *testing.T) {
	saga := heldSaga(domain.StepOrderHold)
	saga.Payload = []byte(`{"items":[],"customerId":"cust-cart","creditReferral":{"reasons":[]}}`)
	logs := captureLogs(t)
	repo, _, _ := reviewRepo(saga)

	if err := NewSagaUseCase(repo, repo, nil).HandleOrderHeld(context.Background(), "saga-1", heldOrderID); err != nil {
		t.Fatal(err)
	}
	for _, r := range logs() {
		if r["msg"] == domain.OperatorReviewLogMessage {
			if r["customerId"] != "cust-cart" {
				t.Errorf("record = %v", r)
			}
			return
		}
	}
	t.Fatalf("no notification in %v", logs())
}

func TestHandleOrderHeld_NotificationToleratesAMissingCustomerAndUnreadableReferral(t *testing.T) {
	saga := heldSaga(domain.StepOrderHold)
	saga.Payload = []byte(`not json`)
	logs := captureLogs(t)
	repo, _, _ := reviewRepo(saga)

	if err := NewSagaUseCase(repo, repo, nil).HandleOrderHeld(context.Background(), "saga-1", heldOrderID); err != nil {
		t.Fatal(err)
	}
	for _, r := range logs() {
		if r["msg"] == domain.OperatorReviewLogMessage {
			if r["customerId"] != "" || r["orderId"] != heldOrderID {
				t.Errorf("record = %v", r)
			}
			return
		}
	}
	t.Fatalf("no %q record in %v", domain.OperatorReviewLogMessage, logs())
}
