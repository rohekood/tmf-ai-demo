// Package usecase holds the credit-check use case.
package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
)

// DefaultBureauTimeout bounds the call to the credit bureau (docs/interfaces/external/credit-bureau.md
// section 5): the checkout's RPC waits 10 s, the consumer's message timeout is 30 s.
const DefaultBureauTimeout = 3 * time.Second

// AssessCredit looks a customer up in Credit Check's own history and in the credit bureau, scores
// the request with the policy and logs the decision.
type AssessCredit struct {
	policy        domain.Policy
	history       ports.HistoryStore
	exemptions    ports.ExemptionStore
	bureau        ports.Bureau
	bureauTimeout time.Duration
	logger        *slog.Logger
	now           func() time.Time
}

// NewAssessCredit wires the use case. now is the clock the tenure is measured against;
// bureauTimeout bounds each call to the bureau (zero or negative: DefaultBureauTimeout).
func NewAssessCredit(policy domain.Policy, history ports.HistoryStore, exemptions ports.ExemptionStore, bureau ports.Bureau,
	bureauTimeout time.Duration, logger *slog.Logger, now func() time.Time) *AssessCredit {
	if bureauTimeout <= 0 {
		bureauTimeout = DefaultBureauTimeout
	}
	return &AssessCredit{policy: policy, history: history, exemptions: exemptions, bureau: bureau, bureauTimeout: bureauTimeout, logger: logger, now: now}
}

// Assess implements ports.AssessUseCase. The customer's facts come from Credit Check's own history
// store and from the credit bureau, never from the caller; a customer with no record is scored on
// a clean one, and where both know a default or an arrears the worse figure counts (a debt known
// to either source is a debt). Nothing is looked up for a request that is refused (invalid, a
// currency without limits) or for an exempt customer, who is approved without scoring: one on the
// stand-in list, or one with an active exemption (not revoked, inside its validity window, for
// this currency or all) in the exemption store, which is read only after the request and its
// currency were accepted, so an exemption never waves through an unsupported currency. An
// exemption store that cannot be read is an error, never "not exempt" and never "exempt": the
// caller fails closed.
//
// A history store that cannot be read is an error, never a clean record: the caller fails closed.
// A bureau that gives no usable answer (outage, timeout, an invalid report) is not an error and
// never an approval: the facts at hand are scored, a decline stands, anything else is a referral
// with BUREAU_UNAVAILABLE, so the order is held for a person (Assessment.WithoutBureau). Only the
// caller giving up (the context is done) is an error. The log line is the audit trail of the
// decision: what was decided for whom, and by which rules.
func (u *AssessCredit) Assess(ctx context.Context, req domain.Request) (domain.Assessment, error) {
	req.CustomerID = domain.CanonicalCustomerID(req.CustomerID)
	app := domain.Application{
		CustomerID: req.CustomerID, MonthlyAmount: req.MonthlyAmount, Currency: req.Currency,
		CartID: req.CartID, OrderID: req.OrderID,
	}
	scored, err := u.policy.Scored(app)
	if err != nil {
		return domain.Assessment{}, err
	}
	var bureauErr error
	if scored {
		exemptions, err := u.exemptions.ActiveFor(ctx, req.CustomerID)
		if err != nil {
			return domain.Assessment{}, fmt.Errorf("read credit exemptions: %w", err)
		}
		app.Exempt = domain.AnyCovers(exemptions, req.CustomerID, req.Currency, u.now())
		scored = !app.Exempt
	}
	if scored {
		h, err := u.history.Find(ctx, req.CustomerID)
		if err != nil {
			return domain.Assessment{}, fmt.Errorf("read credit history: %w", err)
		}
		if h.DefaultsLast24Months < 0 || h.ArrearsAmount < 0 {
			return domain.Assessment{}, errors.New("read credit history: the stored record is corrupt (a negative count or amount)")
		}
		app.TenureMonths = h.TenureMonths(u.now())
		app.DefaultsLast24Months = h.DefaultsLast24Months
		app.ArrearsAmount = h.ArrearsAmount

		report, err := u.lookupBureau(ctx, domain.BureauQuery{CustomerID: req.CustomerID, Currency: domain.NormalizeCurrency(req.Currency)})
		switch {
		case err == nil:
			app.DefaultsLast24Months = max(app.DefaultsLast24Months, report.DefaultsLast24Months)
			app.ArrearsAmount = max(app.ArrearsAmount, report.ArrearsAmount)
		case ctx.Err() != nil:
			return domain.Assessment{}, fmt.Errorf("read credit bureau: %w", err)
		default:
			bureauErr = err
		}
	}
	// Assess cannot fail here: Scored validated the request and every fact is non-negative (the
	// stored record is checked above, the bureau's report is validated). Were it ever to, the zero
	// Assessment has no decision, which no caller accepts.
	out, _ := u.policy.Assess(app)
	if bureauErr != nil {
		out = out.WithoutBureau()
		u.logger.WarnContext(ctx, "credit bureau gave no usable answer; the decision rests on the platform's own history",
			"customerId", out.CustomerID, "cartId", app.CartID, "orderId", app.OrderID, "error", bureauErr)
	}
	u.logger.InfoContext(ctx, "credit check assessed",
		"customerId", out.CustomerID, "cartId", app.CartID, "orderId", app.OrderID, "decision", out.Decision, "score", out.Score,
		"reasons", out.Reasons, "ruleSet", out.RuleSet)
	return out, nil
}

// lookupBureau asks the bureau under its deadline and validates what it answers, so an adapter
// that passes a bad report on cannot move a score.
//
// The deadline is enforced here, not left to the adapter: the call runs in its own goroutine and
// this function returns as soon as the call context is done, even if the adapter ignores the
// context. The goroutine hands its answer over a channel with room for it, so when it finishes
// late it sends, finds no reader and ends: the late answer is dropped unread and nothing is held
// beyond the adapter's own call (an adapter that never returns keeps only that one goroutine).
func (u *AssessCredit) lookupBureau(ctx context.Context, q domain.BureauQuery) (domain.BureauReport, error) {
	callCtx, cancel := context.WithTimeout(ctx, u.bureauTimeout)
	defer cancel()
	type answer struct {
		report domain.BureauReport
		err    error
	}
	answers := make(chan answer, 1)
	go func() {
		report, err := u.bureau.Lookup(callCtx, q)
		answers <- answer{report, err}
	}()
	var a answer
	select {
	case a = <-answers:
	case <-callCtx.Done():
		return domain.BureauReport{}, fmt.Errorf("credit bureau lookup: %w", callCtx.Err())
	}
	if a.err != nil {
		return domain.BureauReport{}, fmt.Errorf("credit bureau lookup: %w", a.err)
	}
	if err := a.report.Validate(q); err != nil {
		return domain.BureauReport{}, err
	}
	return a.report, nil
}
