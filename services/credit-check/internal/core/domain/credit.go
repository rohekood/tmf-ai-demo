// Package domain holds the credit-check rules: a pure, deterministic scoring of one customer.
package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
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
	// ReasonBureauUnavailable: the credit bureau gave no usable answer (outage, timeout, an
	// answer that failed validation), so the customer could not be fully assessed and a person
	// must review the order. It never appears on an approval.
	ReasonBureauUnavailable Reason = "BUREAU_UNAVAILABLE"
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

	highCommitmentPenalty = 60

	approveFrom  = 550 // score at or above: approved
	declineBelow = 400 // score below: declined; in between: referred
)

// ErrInvalidApplication wraps every validation failure of an Application.
var ErrInvalidApplication = errors.New("invalid credit application")

// ErrInvalidCustomerEvent wraps the refusal of a customer event that carries no usable customer
// id or start date: it can never be applied, however often it is redelivered.
var ErrInvalidCustomerEvent = errors.New("invalid customer event")

// ErrUnsupportedCurrency wraps the refusal of an Application whose currency has no configured
// limits. There is no exchange rate: a currency is scored only on a scale written for it.
var ErrUnsupportedCurrency = errors.New("unsupported currency")

// DefaultCurrency is the currency of an application that names none (callers that predate the
// currency policy sent EUR amounts without saying so) and the one that always has limits.
const DefaultCurrency = "EUR"

// Limits are the amount thresholds of the rules in one currency. The score weights are
// currency-free; only these three amounts are money.
type Limits struct {
	// ArrearsLargeFrom: arrears from this amount weigh the large penalty (smaller ones the small).
	ArrearsLargeFrom float64 `json:"arrearsLargeFrom"`
	// ArrearsHardLimit: arrears from this amount decline whatever the score.
	ArrearsHardLimit float64 `json:"arrearsHardLimit"`
	// HighCommitmentFrom: a monthly amount above this adds the high-commitment penalty.
	HighCommitmentFrom float64 `json:"highCommitmentFrom"`
}

// DefaultEURLimits are the limits rules-v1 was written with, and those of EUR unless configured.
var DefaultEURLimits = Limits{ArrearsLargeFrom: 100, ArrearsHardLimit: 500, HighCommitmentFrom: 250}

// ParseCurrencyLimits reads the CREDIT_CURRENCY_LIMITS configuration: a JSON object keyed by ISO
// 4217 code, for example {"GBP":{"arrearsLargeFrom":85,"arrearsHardLimit":430,"highCommitmentFrom":215}}.
// Blank input is no extra currency. Codes are upper-cased; every limit must be positive and the
// large-arrears limit must be under the hard limit. EUR may be listed to override its default.
func ParseCurrencyLimits(raw string) (map[string]Limits, error) {
	out := map[string]Limits{}
	if strings.TrimSpace(raw) == "" {
		return out, nil
	}
	var in map[string]Limits
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return nil, fmt.Errorf("currency limits: %w", err)
	}
	for code, l := range in {
		code = strings.ToUpper(strings.TrimSpace(code))
		if err := validateLimits(code, l); err != nil {
			return nil, fmt.Errorf("currency limits: %w", err)
		}
		if _, dup := out[code]; dup {
			return nil, fmt.Errorf("currency limits: %s is listed twice", code)
		}
		out[code] = l
	}
	return out, nil
}

// validateLimits is the one rule for limits, shared by ParseCurrencyLimits and NewPolicy: the
// code (already upper-cased and trimmed) has 3 letters, every limit is positive and the
// large-arrears limit is under the hard limit.
func validateLimits(code string, l Limits) error {
	switch {
	case len(code) != 3:
		return fmt.Errorf("%q is not a 3-letter currency code", code)
	case l.ArrearsLargeFrom <= 0 || l.ArrearsHardLimit <= 0 || l.HighCommitmentFrom <= 0:
		return fmt.Errorf("%s: every limit must be positive", code)
	case l.ArrearsLargeFrom >= l.ArrearsHardLimit:
		return fmt.Errorf("%s: arrearsLargeFrom must be under arrearsHardLimit", code)
	}
	return nil
}

// Request is what a caller of the credit check sends: who is asking and for how much. The facts
// the rules score (tenure, defaults, arrears) are not part of it: Credit Check looks them up
// itself by CustomerID in its credit-history store (CreditHistory), so no caller can supply, or
// forge, them.
type Request struct {
	CustomerID string
	// MonthlyAmount is the recurring amount the order commits the customer to, in Currency.
	MonthlyAmount float64
	Currency      string
	// CartID and OrderID correlate the decision with the checkout it gates (docs/ANALYSIS_BROADBAND.md
	// s.6.1). They are never scored: only logged, so an audit line is found by either id.
	CartID, OrderID string
}

// CreditHistory is what Credit Check's own credit-history store holds about one customer: the
// customer's start date (learned from the customer events) and the defaults and arrears the
// platform itself recorded. It is Credit Check's own data; the outside agency's report is a
// BureauReport. A customer with no record has a clean history: the zero CreditHistory (no
// defaults, no arrears, a tenure of 0).
type CreditHistory struct {
	// CustomerSince is when the customer's file starts (their tenure counts from it); zero when
	// unknown.
	CustomerSince time.Time
	// DefaultsLast24Months counts missed-payment defaults in the last 24 months.
	DefaultsLast24Months int
	// ArrearsAmount is the overdue balance the customer owes today, in the currency of their market.
	ArrearsAmount float64
}

// TenureMonths is the number of whole months from CustomerSince to now; an unknown or future
// start is 0.
func (h CreditHistory) TenureMonths(now time.Time) int {
	start := h.CustomerSince
	if start.IsZero() || !start.Before(now) {
		return 0
	}
	months := (now.Year()-start.Year())*12 + int(now.Month()-start.Month())
	if now.Before(start.AddDate(0, months, 0)) {
		months--
	}
	return months
}

// Application is the set of facts the rules score: the request joined with the customer's
// credit history and the bureau's report. The use case assembles it; callers never send the history facts.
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
	// Exempt is set by the use case when an active exemption of the credit-exemption store covers
	// the customer in Currency (Exemption.Covers): the customer is approved without scoring, like
	// one on the policy's stand-in list. It never makes an invalid application or an unsupported
	// currency pass: both are refused before it is read.
	Exempt bool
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
	limits map[string]Limits // by upper-case currency code; always holds DefaultCurrency
}

// NewPolicy returns the rules-v1 policy. exempt lists customer ids that are approved without
// scoring in every currency: the stand-in list of CREDIT_EXEMPT_CUSTOMER_IDS, for tests and
// staging (the real exemptions are Exemption data); blank entries are ignored and ids are trimmed. limits are the amount thresholds per currency (see
// ParseCurrencyLimits); EUR has DefaultEURLimits unless listed, any other currency is refused
// with ErrUnsupportedCurrency unless listed. Limits get the same validation as
// ParseCurrencyLimits (3-letter code, positive amounts, large under hard): a zero, negative or
// inverted limit is an error, never a policy that would decline or approve everyone.
func NewPolicy(exempt []string, limits map[string]Limits) (Policy, error) {
	p := Policy{exempt: map[string]struct{}{}, limits: map[string]Limits{DefaultCurrency: DefaultEURLimits}}
	for code, l := range limits {
		code = strings.ToUpper(strings.TrimSpace(code))
		if err := validateLimits(code, l); err != nil {
			return Policy{}, fmt.Errorf("credit policy limits: %w", err)
		}
		p.limits[code] = l
	}
	for _, id := range exempt {
		if id = CanonicalCustomerID(id); id != "" {
			p.exempt[id] = struct{}{}
		}
	}
	return p, nil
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

// Scored reports whether the application is to be scored on credit facts, so the caller knows
// whether to look any up. It fails like Assess does for an invalid application or a currency
// without limits (nothing is looked up for a request that will be refused), and is false for an
// exempt customer, who is approved without scoring.
func (p Policy) Scored(a Application) (bool, error) {
	if err := a.validate(); err != nil {
		return false, err
	}
	if _, err := p.limitsFor(a.Currency); err != nil {
		return false, err
	}
	_, exempt := p.exempt[CanonicalCustomerID(a.CustomerID)]
	return !exempt && !a.Exempt, nil
}

func (p Policy) limitsFor(currency string) (Limits, error) {
	currency = NormalizeCurrency(currency)
	limits, ok := p.limits[currency]
	if !ok {
		return Limits{}, fmt.Errorf("%w: %s", ErrUnsupportedCurrency, currency)
	}
	return limits, nil
}

// NormalizeCurrency upper-cases and trims a currency code; blank is DefaultCurrency.
func NormalizeCurrency(code string) string {
	code = strings.ToUpper(strings.TrimSpace(code))
	if code == "" {
		return DefaultCurrency
	}
	return code
}

// WithoutBureau turns the assessment made on the facts the platform holds itself into the answer
// for a customer whose bureau report could not be had. A decline stands (the facts at hand already
// refuse the order; the bureau could only add to them), anything else becomes a referral with
// ReasonBureauUnavailable added: the order is held for a person, never approved on a record that
// is incomplete. An exempt customer needs no bureau, so the caller never gets here for one.
func (a Assessment) WithoutBureau() Assessment {
	if a.Decision == Declined {
		return a
	}
	a.Decision = Referred
	a.Reasons = append(append([]Reason{}, a.Reasons...), ReasonBureauUnavailable)
	return a
}

// Assess scores the application. The same application always gets the same assessment.
func (p Policy) Assess(a Application) (Assessment, error) {
	if err := a.validate(); err != nil {
		return Assessment{}, err
	}
	limits, err := p.limitsFor(a.Currency)
	if err != nil {
		return Assessment{}, err
	}
	out := Assessment{CustomerID: a.CustomerID, Reasons: []Reason{}, RuleSet: RuleSet}
	if _, exempt := p.exempt[CanonicalCustomerID(a.CustomerID)]; exempt || a.Exempt {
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
		if a.ArrearsAmount >= limits.ArrearsLargeFrom {
			score -= arrearsLargePenalty
		} else {
			score -= arrearsSmallPenalty
		}
		out.Reasons = append(out.Reasons, ReasonArrears)
	}
	hardDecline := a.ArrearsAmount >= limits.ArrearsHardLimit
	if hardDecline {
		out.Reasons = append(out.Reasons, ReasonArrearsLimit)
	}
	if a.MonthlyAmount > limits.HighCommitmentFrom {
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
