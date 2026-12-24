// Package usecase holds the credit-check use case.
package usecase

import (
	"context"
	"log/slog"

	"tmf/services/credit-check/internal/core/domain"
)

// AssessCredit scores an application with the policy and logs the decision.
type AssessCredit struct {
	policy domain.Policy
	logger *slog.Logger
}

// NewAssessCredit wires the use case.
func NewAssessCredit(policy domain.Policy, logger *slog.Logger) *AssessCredit {
	return &AssessCredit{policy: policy, logger: logger}
}

// Assess implements ports.AssessUseCase. The log line is the audit trail of the decision: the
// service keeps no state, so what was decided for whom, and by which rules, is only in the log.
func (u *AssessCredit) Assess(ctx context.Context, app domain.Application) (domain.Assessment, error) {
	out, err := u.policy.Assess(app)
	if err != nil {
		return domain.Assessment{}, err
	}
	u.logger.InfoContext(ctx, "credit check assessed",
		"customerId", out.CustomerID, "cartId", app.CartID, "orderId", app.OrderID, "decision", out.Decision, "score", out.Score,
		"reasons", out.Reasons, "ruleSet", out.RuleSet)
	return out, nil
}
