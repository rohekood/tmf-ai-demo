package domain

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"tmf/pkg/contract"
)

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

func TestSagaInstance_MarshalJSON_ExposesTheFailureReasonOfAFailedSaga(t *testing.T) {
	cases := map[string]struct {
		status  SagaStatus
		history string
		want    string
	}{
		"rejected review":      {SagaStatusFailed, `[{"event":"credit-review-held"},{"event":"credit-review-rejected","reason":"CREDIT_REVIEW_REJECTED"}]`, "CREDIT_REVIEW_REJECTED"},
		"conflict":             {SagaStatusFailed, `[{"event":"credit-review-conflict","reason":"CREDIT_REVIEW_CONFLICT"}]`, "CREDIT_REVIEW_CONFLICT"},
		"last reason wins":     {SagaStatusFailed, `[{"reason":"A"},{"event":"x"},{"reason":"B"}]`, "B"},
		"failed without one":   {SagaStatusFailed, `[{"event":"inventory-failed"}]`, ""},
		"non-string reason":    {SagaStatusFailed, `[{"reason":3}]`, ""},
		"not an array":         {SagaStatusFailed, `{"reason":"X"}`, ""},
		"no history":           {SagaStatusFailed, ``, ""},
		"not failed":           {SagaStatusHeld, `[{"reason":"X"}]`, ""},
		"timed out is no fail": {SagaStatusTimedOut, `[{"reason":"X"}]`, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := SagaInstance{ID: "s1", Status: tc.status, Payload: json.RawMessage(`{"a":1}`)}
			if tc.history != "" {
				s.History = json.RawMessage(tc.history)
			}
			for _, v := range []any{s, &s} {
				raw, err := json.Marshal(v)
				if err != nil {
					t.Fatal(err)
				}
				var got map[string]any
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatal(err)
				}
				reason, has := got["failureReason"]
				if tc.want == "" && has || tc.want != "" && reason != tc.want {
					t.Errorf("failureReason = %v (present %v), want %q in %s", reason, has, tc.want, raw)
				}
				if got["id"] != "s1" || got["status"] != string(tc.status) {
					t.Errorf("other fields lost: %s", raw)
				}
			}
		})
	}
}

func TestSagaInstance_MarshalJSON_UnmarshalsBackWithoutTheDerivedField(t *testing.T) {
	in := SagaInstance{ID: "s1", Status: SagaStatusFailed, History: json.RawMessage(`[{"reason":"R"}]`)}
	raw, _ := json.Marshal(in)
	var out SagaInstance
	if err := json.Unmarshal(raw, &out); err != nil || out.ID != "s1" {
		t.Fatalf("%v %+v", err, out)
	}
}

// The failed-saga fixtures (a rejected review, a declined payment) are shared with the BFF forwarding test and the UI: POCV must produce
// exactly this body (failureReason included) for the saga it describes.
func TestSagaInstance_MarshalJSON_MatchesTheFailedSagaContractFixtures(t *testing.T) {
	for _, name := range []string{"reply.pocv.saga.status.failed-rejected.json", "reply.pocv.saga.status.failed-payment-declined.json"} {
		t.Run(name, func(t *testing.T) { checkFailedSagaFixture(t, "saga/"+name) })
	}
}

func checkFailedSagaFixture(t *testing.T, name string) {
	t.Helper()
	fixture := contract.Fixture(t, name)
	var saga SagaInstance
	if err := json.Unmarshal(fixture, &saga); err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(saga)
	if err != nil {
		t.Fatal(err)
	}
	contract.AssertSameShape(t, name, got)
	var gotMap, wantMap map[string]any
	_ = json.Unmarshal(got, &gotMap)
	_ = json.Unmarshal(fixture, &wantMap)
	if !reflect.DeepEqual(gotMap, wantMap) {
		t.Errorf("POCV body differs from the fixture\n got: %s\nwant: %s", got, fixture)
	}
}

func TestSagaInstance_MarshalJSON_ExposesTheDeclineReasonOfAFailedSaga(t *testing.T) {
	cases := map[string]struct {
		status  SagaStatus
		history string
		want    string
	}{
		"declined":              {SagaStatusFailed, `[{"event":"payment-failed","reason":"PAYMENT_FAILED","declineReason":"AmountAboveThreshold"}]`, "AmountAboveThreshold"},
		"old saga, no decline":  {SagaStatusFailed, `[{"event":"payment-failed","reason":"PAYMENT_FAILED"}]`, ""},
		"newest wins":           {SagaStatusFailed, `[{"declineReason":"A"},{"event":"x"},{"declineReason":"B"}]`, "B"},
		"non-string":            {SagaStatusFailed, `[{"declineReason":3}]`, ""},
		"not an array":          {SagaStatusFailed, `{"declineReason":"X"}`, ""},
		"no history":            {SagaStatusFailed, ``, ""},
		"still compensating":    {SagaStatusCompensating, `[{"declineReason":"X"}]`, ""},
		"timed out is not fail": {SagaStatusTimedOut, `[{"declineReason":"X"}]`, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s := SagaInstance{ID: "s1", Status: tc.status}
			if tc.history != "" {
				s.History = json.RawMessage(tc.history)
			}
			if got := s.DeclineReason(); got != tc.want {
				t.Errorf("DeclineReason() = %q, want %q", got, tc.want)
			}
			raw, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]any
			_ = json.Unmarshal(raw, &got)
			v, has := got["declineReason"]
			if tc.want == "" && has || tc.want != "" && v != tc.want {
				t.Errorf("declineReason = %v (present %v), want %q in %s", v, has, tc.want, raw)
			}
		})
	}
}

func TestNormalizeDeclineReason(t *testing.T) {
	cases := map[string]string{
		"AmountAboveThreshold":     "AmountAboveThreshold",
		"  BillingAccountNotFound": "BillingAccountNotFound",
		"":                         "",
		"   ":                      "",
		"account acct-42 is over":  "",
		"acct-42":                  "",
		"1Bad":                     "",
		strings.Repeat("A", 64):    strings.Repeat("A", 64),
		strings.Repeat("A", 65):    "",
	}
	for in, want := range cases {
		if got := NormalizeDeclineReason(in); got != want {
			t.Errorf("NormalizeDeclineReason(%q) = %q, want %q", in, got, want)
		}
	}
}

// services/order-management (untagged, not edited here) still reads its completed-saga example from the old
// services/self-service/docs/contracts copy; until it moves to testdata/contracts/saga
// (task order-management-saga-contract-fixture-path) the two must stay identical.
func TestLegacySagaStatusCompletedCopyMatchesTheContractFixture(t *testing.T) {
	legacy, err := os.ReadFile("../../../../self-service/docs/contracts/saga-status-completed.json")
	if err != nil {
		t.Fatal(err)
	}
	canonical := contract.Fixture(t, "saga/reply.pocv.saga.status.completed.json")
	if !bytes.Equal(bytes.TrimSpace(legacy), bytes.TrimSpace(canonical)) {
		t.Fatal("services/self-service/docs/contracts/saga-status-completed.json differs from testdata/contracts/saga/reply.pocv.saga.status.completed.json; keep them identical")
	}
}
