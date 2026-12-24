package usecase_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/usecase"
)

var now = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

// fakeStore is the credit-history store: one history per customer id, a customer without one has
// a clean history, and err (when set) is what every lookup fails with. lookups counts the reads.
type fakeStore struct {
	byCustomer map[string]domain.CreditHistory
	err        error
	lookups    []string
}

func (f *fakeStore) Find(_ context.Context, customerID string) (domain.CreditHistory, error) {
	f.lookups = append(f.lookups, customerID)
	return f.byCustomer[customerID], f.err
}

func newUseCase(store *fakeStore, logger *slog.Logger) *usecase.AssessCredit {
	return usecase.NewAssessCredit(domain.NewPolicy(nil, nil), store, logger, func() time.Time { return now })
}

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

// The facts the rules score come from the store, looked up by customer id.
func TestAssessScoresTheCustomersStoredHistory(t *testing.T) {
	store := &fakeStore{byCustomer: map[string]domain.CreditHistory{
		"c-1": {DefaultsLast24Months: 2},
		"c-2": {CustomerSince: now.AddDate(-3, 0, 0)},
		"c-3": {ArrearsAmount: 100},
	}}
	uc := newUseCase(store, discard())

	declined, err := uc.Assess(context.Background(), domain.Request{CustomerID: "c-1"})
	require.NoError(t, err)
	assert.Equal(t, domain.Declined, declined.Decision)
	assert.Equal(t, []domain.Reason{domain.ReasonPriorDefaults}, declined.Reasons)

	approved, err := uc.Assess(context.Background(), domain.Request{CustomerID: "c-2"})
	require.NoError(t, err)
	assert.Equal(t, domain.Approved, approved.Decision)
	assert.Equal(t, 610, approved.Score, "the tenure is measured from the stored customer-since date at the clock's now")

	referred, err := uc.Assess(context.Background(), domain.Request{CustomerID: "c-3"})
	require.NoError(t, err)
	assert.Equal(t, domain.Referred, referred.Decision)
	assert.Equal(t, []string{"c-1", "c-2", "c-3"}, store.lookups)
}

// A customer with no record has a clean one, not a failure.
func TestAssessScoresACustomerWithNoRecordAsClean(t *testing.T) {
	got, err := newUseCase(&fakeStore{}, discard()).Assess(context.Background(), domain.Request{CustomerID: "unknown", MonthlyAmount: 49.9})
	require.NoError(t, err)
	assert.Equal(t, domain.Approved, got.Decision)
	assert.Equal(t, 550, got.Score)
}

// A store that cannot be read is an error, never a clean record: the caller fails closed.
func TestAssessFailsWhenTheHistoryCannotBeRead(t *testing.T) {
	boom := errors.New("connection refused")
	_, err := newUseCase(&fakeStore{err: boom}, discard()).Assess(context.Background(), domain.Request{CustomerID: "c-1"})
	require.ErrorIs(t, err, boom)
	assert.NotErrorIs(t, err, domain.ErrInvalidApplication)
}

func TestAssessPropagatesValidationErrorsWithoutReadingTheStore(t *testing.T) {
	store := &fakeStore{}
	_, err := newUseCase(store, discard()).Assess(context.Background(), domain.Request{})
	require.ErrorIs(t, err, domain.ErrInvalidApplication)
	assert.Empty(t, store.lookups, "a request with no customer has nothing to look up")
}

func TestAssessPropagatesAnUnsupportedCurrency(t *testing.T) {
	_, err := newUseCase(&fakeStore{}, discard()).Assess(context.Background(), domain.Request{CustomerID: "c-1", Currency: "USD"})
	require.ErrorIs(t, err, domain.ErrUnsupportedCurrency)
}

// The decision is the audit trail of a credit check: it is logged with the customer, the
// outcome, the score and the reasons.
func TestAssessLogsTheDecision(t *testing.T) {
	var buf bytes.Buffer
	store := &fakeStore{byCustomer: map[string]domain.CreditHistory{"c-9": {ArrearsAmount: 100}}}
	uc := newUseCase(store, slog.New(slog.NewJSONHandler(&buf, nil)))
	_, err := uc.Assess(context.Background(), domain.Request{CustomerID: "c-9"})
	require.NoError(t, err)
	out := buf.String()
	for _, want := range []string{`"customerId":"c-9"`, `"decision":"referred"`, `"score":400`, `ARREARS`, domain.RuleSet} {
		assert.Contains(t, out, want)
	}
}

// docs/ANALYSIS_BROADBAND.md s.6.1: every log line carries orderId, customerId and cartId, so the
// decision of one checkout is found by either id. The caller passes the ids; they are not scored.
func TestAssessLogsTheCorrelationIDs(t *testing.T) {
	var buf bytes.Buffer
	uc := newUseCase(&fakeStore{}, slog.New(slog.NewJSONHandler(&buf, nil)))
	got, err := uc.Assess(context.Background(), domain.Request{CustomerID: "c-9", CartID: "cart-7", OrderID: "order-5"})
	require.NoError(t, err)
	assert.Equal(t, domain.Approved, got.Decision)
	out := buf.String()
	for _, want := range []string{`"customerId":"c-9"`, `"cartId":"cart-7"`, `"orderId":"order-5"`} {
		assert.Contains(t, out, want)
	}
}
