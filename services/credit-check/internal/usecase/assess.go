// Package usecase holds the credit-check use case.
package usecase

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
)

// AssessCredit looks a customer's credit history up, scores the request with the policy and logs
// the decision.
type AssessCredit struct {
	policy  domain.Policy
	history ports.HistoryStore
	logger  *slog.Logger
	now     func() time.Time
}

// NewAssessCredit wires the use case. now is the clock the tenure is measured against.
func NewAssessCredit(policy domain.Policy, history ports.HistoryStore, logger *slog.Logger, now func() time.Time) *AssessCredit {
	return &AssessCredit{policy: policy, history: history, logger: logger, now: now}
}

// Assess implements ports.AssessUseCase. The customer's facts come from the credit-history store,
// never from the caller; a customer with no record is scored on a clean one. A store that cannot
// be read is an error, never a clean record: the caller fails closed. The log line is the audit
// trail of the decision: what was decided for whom, and by which rules.
func (u *AssessCredit) Assess(ctx context.Context, req domain.Request) (domain.Assessment, error) {
	app := domain.Application{
		CustomerID: req.CustomerID, MonthlyAmount: req.MonthlyAmount, Currency: req.Currency,
		CartID: req.CartID, OrderID: req.OrderID,
	}
	// A blank customer id is invalid and needs no lookup: the policy refuses it below.
	if strings.TrimSpace(req.CustomerID) != "" {
		h, err := u.history.Find(ctx, req.CustomerID)
		if err != nil {
			return domain.Assessment{}, fmt.Errorf("read credit history: %w", err)
		}
		app.TenureMonths = h.TenureMonths(u.now())
		app.DefaultsLast24Months = h.DefaultsLast24Months
		app.ArrearsAmount = h.ArrearsAmount
	}
	out, err := u.policy.Assess(app)
	if err != nil {
		return domain.Assessment{}, err
	}
	u.logger.InfoContext(ctx, "credit check assessed",
		"customerId", out.CustomerID, "cartId", app.CartID, "orderId", app.OrderID, "decision", out.Decision, "score", out.Score,
		"reasons", out.Reasons, "ruleSet", out.RuleSet)
	return out, nil
}
