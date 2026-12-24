package usecase_test

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/usecase"
)

func TestAssessReturnsThePolicyDecision(t *testing.T) {
	uc := usecase.NewAssessCredit(domain.NewPolicy(nil, nil), slog.New(slog.DiscardHandler))
	got, err := uc.Assess(context.Background(), domain.Application{CustomerID: "c-1", DefaultsLast24Months: 2})
	require.NoError(t, err)
	assert.Equal(t, domain.Declined, got.Decision)
}

func TestAssessPropagatesValidationErrors(t *testing.T) {
	uc := usecase.NewAssessCredit(domain.NewPolicy(nil, nil), slog.New(slog.DiscardHandler))
	_, err := uc.Assess(context.Background(), domain.Application{})
	require.ErrorIs(t, err, domain.ErrInvalidApplication)
}

// The decision is the audit trail of a credit check: it is logged with the customer, the
// outcome, the score and the reasons.
func TestAssessLogsTheDecision(t *testing.T) {
	var buf bytes.Buffer
	uc := usecase.NewAssessCredit(domain.NewPolicy(nil, nil), slog.New(slog.NewJSONHandler(&buf, nil)))
	_, err := uc.Assess(context.Background(), domain.Application{CustomerID: "c-9", ArrearsAmount: 100})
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
	uc := usecase.NewAssessCredit(domain.NewPolicy(nil, nil), slog.New(slog.NewJSONHandler(&buf, nil)))
	got, err := uc.Assess(context.Background(), domain.Application{CustomerID: "c-9", CartID: "cart-7", OrderID: "order-5"})
	require.NoError(t, err)
	assert.Equal(t, domain.Approved, got.Decision)
	out := buf.String()
	for _, want := range []string{`"customerId":"c-9"`, `"cartId":"cart-7"`, `"orderId":"order-5"`} {
		assert.Contains(t, out, want)
	}
}
