package domain_test

import (
	"errors"
	"testing"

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
	policy := domain.NewPolicy([]string{"vip-1"})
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
	policy := domain.NewPolicy(nil)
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
	policy := domain.NewPolicy(nil)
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
	policy := domain.NewPolicy([]string{"", "  ", " vip-2 "})
	app := clean()
	app.CustomerID = "vip-2"
	got, err := policy.Assess(app)
	require.NoError(t, err)
	assert.Equal(t, []domain.Reason{domain.ReasonExempt}, got.Reasons)
}

func TestNewPolicyNeverExemptsTheBlankCustomer(t *testing.T) {
	policy := domain.NewPolicy([]string{""})
	app := clean()
	app.CustomerID = ""
	_, err := policy.Assess(app)
	require.ErrorIs(t, err, domain.ErrInvalidApplication)
}
