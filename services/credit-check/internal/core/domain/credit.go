// Package domain holds the credit-check rules: a pure, deterministic scoring of one customer.
package domain

import (
	"errors"
	"fmt"
	"strings"
)

// RuleSet names the version of the rules that produced an assessment. It is part of every answer
// so a stored or logged decision can be traced to the rules in force; bump it when a weight or a
// threshold changes.
const RuleSet = "rules-v1"

// Decision is the outcome of a credit check.
type Decision string

const (
	// Approved: the customer may check out.
	Approved Decision = "approved"
	// Referred: a person must review the customer before the order proceeds.
	Referred Decision = "referred"
	// Declined: the order must not proceed.
	Declined Decision = "declined"
)

// Reason is a stable code for a rule that applied to an assessment. Codes are part of the
// contract with the caller (it may map them to messages), so they never change meaning.
type Reason string

const (
	ReasonTenure12       Reason = "TENURE_12M"
	ReasonTenure24       Reason = "TENURE_24M"
	ReasonPriorDefaults  Reason = "PRIOR_DEFAULTS"
	ReasonArrears        Reason = "ARREARS"
	ReasonArrearsLimit   Reason = "ARREARS_LIMIT_EXCEEDED"
	ReasonHighCommitment Reason = "HIGH_MONTHLY_COMMITMENT"
	ReasonExempt         Reason = "EXEMPT_CUSTOMER"
)

// Scoring weights and thresholds of rules-v1.
const (
	baseScore = 550

	tenure12Months = 12
	tenure24Months = 24
	tenure12Bonus  = 30
	tenure24Bonus  = 60

	defaultPenalty = 120
	maxDefaults    = 3 // defaults beyond this count add no further penalty

	arrearsSmallPenalty = 60
	arrearsLargePenalty = 150
	arrearsLargeFrom    = 100.0 // arrears from this amount weigh the large penalty
	arrearsHardLimit    = 500.0 // arrears from this amount decline whatever the score

	highCommitmentFrom    = 250.0 // a monthly amount above this adds a penalty
	highCommitmentPenalty = 60

	approveFrom  = 550 // score at or above: approved
	declineBelow = 400 // score below: declined; in between: referred
)

// ErrInvalidApplication wraps every validation failure of an Application.
var ErrInvalidApplication = errors.New("invalid credit application")

// Application is what the caller knows about the customer and the order. The service holds no
// customer data of its own (it has no bureau and no database), so the caller supplies the facts
// the rules score.
type Application struct {
	CustomerID string
	// MonthlyAmount is the recurring amount the order commits the customer to, in Currency.
	MonthlyAmount float64
	Currency      string
	// TenureMonths is how long the customer has been with the operator.
	TenureMonths int
	// DefaultsLast24Months counts missed-payment defaults in the last 24 months.
	DefaultsLast24Months int
	// ArrearsAmount is the overdue balance the customer owes today, in Currency.
	ArrearsAmount float64
	// CartID and OrderID correlate the decision with the checkout it gates (docs/ANALYSIS_BROADBAND.md
	// s.6.1). They are never scored: only logged, so an audit line is found by either id.
	CartID, OrderID string
}

// Assessment is the answer to a credit check.
type Assessment struct {
	CustomerID string
	Decision   Decision
	// Score is the rules-v1 score; 0 for an exempt customer, who is not scored.
	Score int
	// Reasons lists the rules that applied, in rule order. Never nil.
	Reasons []Reason
	RuleSet string
}

// Policy applies the rules. It is immutable after NewPolicy, so it is safe for concurrent use.
type Policy struct {
	exempt map[string]struct{}
}

// NewPolicy returns the rules-v1 policy. exempt lists customer ids that are approved without
// scoring (the broadband analysis's SKIP_CREDIT_CHECK list, for example VIP customers); blank
// entries are ignored and ids are trimmed.
func NewPolicy(exempt []string) Policy {
	p := Policy{exempt: map[string]struct{}{}}
	for _, id := range exempt {
		if id = strings.TrimSpace(id); id != "" {
			p.exempt[id] = struct{}{}
		}
	}
	return p
}

func (a Application) validate() error {
	switch {
	case strings.TrimSpace(a.CustomerID) == "":
		return fmt.Errorf("%w: customerId is required", ErrInvalidApplication)
	case a.TenureMonths < 0:
		return fmt.Errorf("%w: tenureMonths must not be negative", ErrInvalidApplication)
	case a.DefaultsLast24Months < 0:
		return fmt.Errorf("%w: defaultsLast24Months must not be negative", ErrInvalidApplication)
	case a.ArrearsAmount < 0:
		return fmt.Errorf("%w: arrearsAmount must not be negative", ErrInvalidApplication)
	case a.MonthlyAmount < 0:
		return fmt.Errorf("%w: monthlyAmount must not be negative", ErrInvalidApplication)
	}
	return nil
}

// Assess scores the application. The same application always gets the same assessment.
func (p Policy) Assess(a Application) (Assessment, error) {
	if err := a.validate(); err != nil {
		return Assessment{}, err
	}
	out := Assessment{CustomerID: a.CustomerID, Reasons: []Reason{}, RuleSet: RuleSet}
	if _, ok := p.exempt[a.CustomerID]; ok {
		out.Decision, out.Reasons = Approved, append(out.Reasons, ReasonExempt)
		return out, nil
	}

	score := baseScore
	switch {
	case a.TenureMonths >= tenure24Months:
		score += tenure24Bonus
		out.Reasons = append(out.Reasons, ReasonTenure24)
	case a.TenureMonths >= tenure12Months:
		score += tenure12Bonus
		out.Reasons = append(out.Reasons, ReasonTenure12)
	}
	if a.DefaultsLast24Months > 0 {
		score -= min(a.DefaultsLast24Months, maxDefaults) * defaultPenalty
		out.Reasons = append(out.Reasons, ReasonPriorDefaults)
	}
	if a.ArrearsAmount > 0 {
		if a.ArrearsAmount >= arrearsLargeFrom {
			score -= arrearsLargePenalty
		} else {
			score -= arrearsSmallPenalty
		}
		out.Reasons = append(out.Reasons, ReasonArrears)
	}
	hardDecline := a.ArrearsAmount >= arrearsHardLimit
	if hardDecline {
		out.Reasons = append(out.Reasons, ReasonArrearsLimit)
	}
	if a.MonthlyAmount > highCommitmentFrom {
		score -= highCommitmentPenalty
		out.Reasons = append(out.Reasons, ReasonHighCommitment)
	}

	out.Score = score
	switch {
	case hardDecline || score < declineBelow:
		out.Decision = Declined
	case score >= approveFrom:
		out.Decision = Approved
	default:
		out.Decision = Referred
	}
	return out, nil
}
