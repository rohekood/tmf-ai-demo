package domain_test

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/credit-check/internal/core/domain"
)

func clean() domain.Application {
	return domain.Application{CustomerID: "c-1", MonthlyAmount: 50, Currency: "EUR"}
}

// The rule table is the contract: every row pins a decision, the score it comes from and the
// reasons that explain it, so a threshold or weight change is a visible test change.
func TestAssess(t *testing.T) {
	policy := mustPolicy([]string{"vip-1"}, nil)
	tests := []struct {
		name    string
		mutate  func(*domain.Application)
		id      string
		want    domain.Decision
		score   int
		reasons []domain.Reason
	}{
		{"clean new customer is approved at the base score", func(*domain.Application) {}, "", domain.Approved, 550, []domain.Reason{}},
		{"12 months of tenure adds 30", func(a *domain.Application) { a.TenureMonths = 12 }, "", domain.Approved, 580, []domain.Reason{domain.ReasonTenure12}},
		{"24 months of tenure adds 60", func(a *domain.Application) { a.TenureMonths = 24 }, "", domain.Approved, 610, []domain.Reason{domain.ReasonTenure24}},
		{"11 months earns no tenure credit", func(a *domain.Application) { a.TenureMonths = 11 }, "", domain.Approved, 550, []domain.Reason{}},
		{"one default of a long customer is referred", func(a *domain.Application) { a.TenureMonths = 24; a.DefaultsLast24Months = 1 }, "", domain.Referred, 490, []domain.Reason{domain.ReasonTenure24, domain.ReasonPriorDefaults}},
		{"two defaults of a new customer are declined", func(a *domain.Application) { a.DefaultsLast24Months = 2 }, "", domain.Declined, 310, []domain.Reason{domain.ReasonPriorDefaults}},
		{"three defaults take the full capped penalty", func(a *domain.Application) { a.DefaultsLast24Months = 3 }, "", domain.Declined, 190, []domain.Reason{domain.ReasonPriorDefaults}},
		{"a fourth default adds no further penalty", func(a *domain.Application) { a.DefaultsLast24Months = 4 }, "", domain.Declined, 190, []domain.Reason{domain.ReasonPriorDefaults}},
		{"defaults count at most three", func(a *domain.Application) { a.DefaultsLast24Months = 9 }, "", domain.Declined, 190, []domain.Reason{domain.ReasonPriorDefaults}},
		{"small arrears are referred", func(a *domain.Application) { a.ArrearsAmount = 40 }, "", domain.Referred, 490, []domain.Reason{domain.ReasonArrears}},
		{"arrears of 100 are referred at the decline boundary", func(a *domain.Application) { a.ArrearsAmount = 100 }, "", domain.Referred, 400, []domain.Reason{domain.ReasonArrears}},
		{"arrears just under 100 weigh less", func(a *domain.Application) { a.ArrearsAmount = 99.99 }, "", domain.Referred, 490, []domain.Reason{domain.ReasonArrears}},
		{"a high monthly commitment is referred", func(a *domain.Application) { a.MonthlyAmount = 250.01 }, "", domain.Referred, 490, []domain.Reason{domain.ReasonHighCommitment}},
		{"a commitment of exactly 250 is not high", func(a *domain.Application) { a.MonthlyAmount = 250 }, "", domain.Approved, 550, []domain.Reason{}},
		{"arrears and a high commitment add up to a decline", func(a *domain.Application) { a.ArrearsAmount = 100; a.MonthlyAmount = 300 }, "", domain.Declined, 340, []domain.Reason{domain.ReasonArrears, domain.ReasonHighCommitment}},
		{"arrears of 500 decline whatever the score", func(a *domain.Application) { a.ArrearsAmount = 500; a.TenureMonths = 36 }, "", domain.Declined, 460, []domain.Reason{domain.ReasonTenure24, domain.ReasonArrears, domain.ReasonArrearsLimit}},
		{"arrears of 499.99 stay under the hard limit", func(a *domain.Application) { a.ArrearsAmount = 499.99; a.TenureMonths = 36 }, "", domain.Referred, 460, []domain.Reason{domain.ReasonTenure24, domain.ReasonArrears}},
		{"an exempt customer is approved without scoring", func(a *domain.Application) { a.DefaultsLast24Months = 5; a.ArrearsAmount = 900 }, "vip-1", domain.Approved, 0, []domain.Reason{domain.ReasonExempt}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := clean()
			if tc.id != "" {
				app.CustomerID = tc.id
			}
			tc.mutate(&app)
			got, err := policy.Assess(app)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Decision)
			assert.Equal(t, tc.score, got.Score)
			assert.Equal(t, tc.reasons, got.Reasons)
			assert.Equal(t, app.CustomerID, got.CustomerID)
			assert.Equal(t, domain.RuleSet, got.RuleSet)
		})
	}
}

func TestAssessIsDeterministic(t *testing.T) {
	policy := mustPolicy(nil, nil)
	app := clean()
	app.TenureMonths, app.ArrearsAmount = 30, 120
	first, err := policy.Assess(app)
	require.NoError(t, err)
	for range 5 {
		again, err := policy.Assess(app)
		require.NoError(t, err)
		assert.Equal(t, first, again)
	}
}

func TestAssessRejectsAnInvalidApplication(t *testing.T) {
	policy := mustPolicy(nil, nil)
	tests := []struct {
		name   string
		mutate func(*domain.Application)
		want   string
	}{
		{"no customer", func(a *domain.Application) { a.CustomerID = "  " }, "customerId is required"},
		{"negative tenure", func(a *domain.Application) { a.TenureMonths = -1 }, "tenureMonths must not be negative"},
		{"negative defaults", func(a *domain.Application) { a.DefaultsLast24Months = -1 }, "defaultsLast24Months must not be negative"},
		{"negative arrears", func(a *domain.Application) { a.ArrearsAmount = -0.01 }, "arrearsAmount must not be negative"},
		{"negative monthly amount", func(a *domain.Application) { a.MonthlyAmount = -5 }, "monthlyAmount must not be negative"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			app := clean()
			tc.mutate(&app)
			_, err := policy.Assess(app)
			require.Error(t, err)
			assert.True(t, errors.Is(err, domain.ErrInvalidApplication))
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestNewPolicyIgnoresBlankExemptions(t *testing.T) {
	policy := mustPolicy([]string{"", "  ", " vip-2 "}, nil)
	app := clean()
	app.CustomerID = "vip-2"
	got, err := policy.Assess(app)
	require.NoError(t, err)
	assert.Equal(t, []domain.Reason{domain.ReasonExempt}, got.Reasons)
}

func TestNewPolicyNeverExemptsTheBlankCustomer(t *testing.T) {
	policy := mustPolicy([]string{""}, nil)
	app := clean()
	app.CustomerID = ""
	_, err := policy.Assess(app)
	require.ErrorIs(t, err, domain.ErrInvalidApplication)
}

var gbp = map[string]domain.Limits{"GBP": {ArrearsLargeFrom: 85, ArrearsHardLimit: 430, HighCommitmentFrom: 215}}

func assessIn(t *testing.T, limits map[string]domain.Limits, mutate func(*domain.Application)) domain.Assessment {
	t.Helper()
	app := clean()
	mutate(&app)
	got, err := mustPolicy(nil, limits).Assess(app)
	require.NoError(t, err)
	return got
}

// Each configured currency is scored on its own scale: the boundary of every threshold is pinned
// on both sides, for EUR (the default) and for a configured currency.
func TestAssessScoresEachCurrencyOnItsOwnLimits(t *testing.T) {
	tests := []struct {
		name     string
		currency string
		mutate   func(*domain.Application)
		want     domain.Decision
		score    int
		reasons  []domain.Reason
	}{
		{"EUR 250 is not a high commitment", "EUR", func(a *domain.Application) { a.MonthlyAmount = 250 }, domain.Approved, 550, []domain.Reason{}},
		{"EUR 250.01 is", "EUR", func(a *domain.Application) { a.MonthlyAmount = 250.01 }, domain.Referred, 490, []domain.Reason{domain.ReasonHighCommitment}},
		{"GBP 215 is not a high commitment", "GBP", func(a *domain.Application) { a.MonthlyAmount = 215 }, domain.Approved, 550, []domain.Reason{}},
		{"GBP 215.01 is", "GBP", func(a *domain.Application) { a.MonthlyAmount = 215.01 }, domain.Referred, 490, []domain.Reason{domain.ReasonHighCommitment}},
		{"GBP 230 would not be high in EUR terms", "GBP", func(a *domain.Application) { a.MonthlyAmount = 230 }, domain.Referred, 490, []domain.Reason{domain.ReasonHighCommitment}},
		{"GBP arrears of 84.99 weigh the small penalty", "GBP", func(a *domain.Application) { a.ArrearsAmount = 84.99 }, domain.Referred, 490, []domain.Reason{domain.ReasonArrears}},
		{"GBP arrears of 85 weigh the large penalty", "GBP", func(a *domain.Application) { a.ArrearsAmount = 85 }, domain.Referred, 400, []domain.Reason{domain.ReasonArrears}},
		{"EUR arrears of 85 still weigh the small penalty", "EUR", func(a *domain.Application) { a.ArrearsAmount = 85 }, domain.Referred, 490, []domain.Reason{domain.ReasonArrears}},
		{"GBP arrears of 429.99 are under the hard limit", "GBP", func(a *domain.Application) { a.ArrearsAmount = 429.99; a.TenureMonths = 36 }, domain.Referred, 460, []domain.Reason{domain.ReasonTenure24, domain.ReasonArrears}},
		{"GBP arrears of 430 decline whatever the score", "GBP", func(a *domain.Application) { a.ArrearsAmount = 430; a.TenureMonths = 36 }, domain.Declined, 460, []domain.Reason{domain.ReasonTenure24, domain.ReasonArrears, domain.ReasonArrearsLimit}},
		{"EUR arrears of 430 stay under the EUR hard limit", "EUR", func(a *domain.Application) { a.ArrearsAmount = 430; a.TenureMonths = 36 }, domain.Referred, 460, []domain.Reason{domain.ReasonTenure24, domain.ReasonArrears}},
		{"a lower-case code with blanks is the same currency", " gbp ", func(a *domain.Application) { a.MonthlyAmount = 215.01 }, domain.Referred, 490, []domain.Reason{domain.ReasonHighCommitment}},
		{"a blank currency is EUR", "", func(a *domain.Application) { a.MonthlyAmount = 250.01 }, domain.Referred, 490, []domain.Reason{domain.ReasonHighCommitment}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := assessIn(t, gbp, func(a *domain.Application) { a.Currency = tc.currency; tc.mutate(a) })
			assert.Equal(t, tc.want, got.Decision)
			assert.Equal(t, tc.score, got.Score)
			assert.Equal(t, tc.reasons, got.Reasons)
		})
	}
}

func TestAssessRefusesACurrencyWithoutLimits(t *testing.T) {
	for _, currency := range []string{"GBP", "USD"} {
		app := clean()
		app.Currency = currency
		_, err := mustPolicy(nil, map[string]domain.Limits{"SEK": gbp["GBP"]}).Assess(app)
		require.ErrorIs(t, err, domain.ErrUnsupportedCurrency)
		assert.NotErrorIs(t, err, domain.ErrInvalidApplication)
		assert.Contains(t, err.Error(), currency)
	}
}

func TestConfiguredLimitsCanOverrideEUR(t *testing.T) {
	got := assessIn(t, map[string]domain.Limits{"eur": {ArrearsLargeFrom: 10, ArrearsHardLimit: 20, HighCommitmentFrom: 30}},
		func(a *domain.Application) { a.MonthlyAmount = 31 })
	assert.Equal(t, []domain.Reason{domain.ReasonHighCommitment}, got.Reasons)
}

func TestNewPolicyRejectsInvalidLimits(t *testing.T) {
	ok := domain.Limits{ArrearsLargeFrom: 85, ArrearsHardLimit: 430, HighCommitmentFrom: 215}
	bad := map[string]map[string]domain.Limits{
		"bad code":      {"POUND": ok},
		"zero limit":    {"GBP": {ArrearsLargeFrom: 0, ArrearsHardLimit: 430, HighCommitmentFrom: 215}},
		"zero high":     {"GBP": {ArrearsLargeFrom: 85, ArrearsHardLimit: 430}},
		"negative":      {"GBP": {ArrearsLargeFrom: -1, ArrearsHardLimit: 430, HighCommitmentFrom: 215}},
		"inverted":      {"GBP": {ArrearsLargeFrom: 500, ArrearsHardLimit: 430, HighCommitmentFrom: 215}},
		"equal":         {"GBP": {ArrearsLargeFrom: 430, ArrearsHardLimit: 430, HighCommitmentFrom: 215}},
		"EUR overriden": {"eur": {ArrearsLargeFrom: 10, ArrearsHardLimit: 5, HighCommitmentFrom: 1}},
	}
	for name, limits := range bad {
		t.Run(name, func(t *testing.T) {
			_, err := domain.NewPolicy(nil, limits)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "credit policy limits")
		})
	}
	t.Run("valid limits", func(t *testing.T) {
		_, err := domain.NewPolicy(nil, map[string]domain.Limits{" gbp ": ok})
		require.NoError(t, err)
	})
}

func TestParseCurrencyLimits(t *testing.T) {
	t.Run("blank is no extra currency", func(t *testing.T) {
		got, err := domain.ParseCurrencyLimits("  ")
		require.NoError(t, err)
		assert.Empty(t, got)
	})
	t.Run("codes are upper-cased", func(t *testing.T) {
		got, err := domain.ParseCurrencyLimits(`{"gbp":{"arrearsLargeFrom":85,"arrearsHardLimit":430,"highCommitmentFrom":215}}`)
		require.NoError(t, err)
		assert.Equal(t, gbp, got)
	})
	bad := map[string]string{
		"not JSON":             `{`,
		"unknown field":        `{"GBP":{"arrearsLargeFrom":85,"arrearsHardLimit":430,"highCommitmentFrom":215,"x":1}}`,
		"bad code":             `{"POUND":{"arrearsLargeFrom":85,"arrearsHardLimit":430,"highCommitmentFrom":215}}`,
		"missing limit":        `{"GBP":{"arrearsLargeFrom":85,"arrearsHardLimit":430}}`,
		"zero large limit":     `{"GBP":{"arrearsLargeFrom":0,"arrearsHardLimit":430,"highCommitmentFrom":215}}`,
		"zero high limit":      `{"GBP":{"arrearsLargeFrom":85,"arrearsHardLimit":430,"highCommitmentFrom":0}}`,
		"negative limit":       `{"GBP":{"arrearsLargeFrom":-1,"arrearsHardLimit":430,"highCommitmentFrom":215}}`,
		"large over hard":      `{"GBP":{"arrearsLargeFrom":430,"arrearsHardLimit":430,"highCommitmentFrom":215}}`,
		"duplicate after case": `{"GBP":{"arrearsLargeFrom":85,"arrearsHardLimit":430,"highCommitmentFrom":215},"gbp":{"arrearsLargeFrom":85,"arrearsHardLimit":430,"highCommitmentFrom":215}}`,
	}
	for name, raw := range bad {
		t.Run(name, func(t *testing.T) {
			_, err := domain.ParseCurrencyLimits(raw)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "currency limits")
		})
	}
}

// Tenure counts whole months from the file's start; an unknown or future start is no tenure.
func TestCreditHistoryTenureMonths(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		start time.Time
		want  int
	}{
		{"unknown start", time.Time{}, 0},
		{"future start", now.AddDate(0, 0, 1), 0},
		{"starts now", now, 0},
		{"a day short of one month", now.AddDate(0, -1, 1), 0},
		{"one month", now.AddDate(0, -1, 0), 1},
		{"two years", now.AddDate(-2, 0, 0), 24},
		{"a day short of two years", now.AddDate(-2, 0, 1), 23},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, domain.CreditHistory{CustomerSince: tc.start}.TenureMonths(now))
		})
	}
}

// An application the exemption store found an exemption for is approved without scoring, like a
// stand-in one; Scored says no lookup is needed, but only after the request and its currency
// were accepted.
func TestApplicationExemptIsApprovedWithoutScoring(t *testing.T) {
	policy := mustPolicy(nil, gbp)
	app := clean()
	app.DefaultsLast24Months, app.ArrearsAmount, app.Exempt = 5, 900, true
	got, err := policy.Assess(app)
	require.NoError(t, err)
	assert.Equal(t, domain.Approved, got.Decision)
	assert.Equal(t, 0, got.Score)
	assert.Equal(t, []domain.Reason{domain.ReasonExempt}, got.Reasons)

	scored, err := policy.Scored(app)
	require.NoError(t, err)
	assert.False(t, scored)
	app.Exempt = false
	scored, err = policy.Scored(app)
	require.NoError(t, err)
	assert.True(t, scored)

	app.Exempt, app.Currency = true, "USD"
	_, err = policy.Assess(app)
	require.ErrorIs(t, err, domain.ErrUnsupportedCurrency)
	_, err = policy.Scored(app)
	require.ErrorIs(t, err, domain.ErrUnsupportedCurrency)
	app.CustomerID = ""
	_, err = policy.Scored(app)
	require.ErrorIs(t, err, domain.ErrInvalidApplication)
}
