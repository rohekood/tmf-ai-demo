package domain_test

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/credit-check/internal/core/domain"
)

func TestBureauReportValidate(t *testing.T) {
	q := domain.BureauQuery{CustomerID: "c-1", Currency: "GBP"}
	for name, tc := range map[string]struct {
		report domain.BureauReport
		want   string // error text, empty: valid
	}{
		"a clean report":                   {domain.BureauReport{Currency: "GBP"}, ""},
		"a full report":                    {domain.BureauReport{DefaultsLast24Months: 2, ArrearsAmount: 12.5, Currency: "GBP"}, ""},
		"the currency is case-insensitive": {domain.BureauReport{Currency: " gbp "}, ""},
		"negative defaults":                {domain.BureauReport{DefaultsLast24Months: -1, Currency: "GBP"}, "negative defaults count"},
		"negative arrears":                 {domain.BureauReport{ArrearsAmount: -0.01, Currency: "GBP"}, "negative or not a finite"},
		"NaN arrears":                      {domain.BureauReport{ArrearsAmount: math.NaN(), Currency: "GBP"}, "negative or not a finite"},
		"infinite arrears":                 {domain.BureauReport{ArrearsAmount: math.Inf(1), Currency: "GBP"}, "negative or not a finite"},
		"another currency":                 {domain.BureauReport{Currency: "EUR"}, `reported in currency "EUR", asked for "GBP"`},
		"no currency":                      {domain.BureauReport{}, `reported in currency ""`},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.report.Validate(q)
			if tc.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, domain.ErrInvalidBureauReport)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestNormalizeCurrency(t *testing.T) {
	assert.Equal(t, "EUR", domain.NormalizeCurrency(""))
	assert.Equal(t, "EUR", domain.NormalizeCurrency("  "))
	assert.Equal(t, "GBP", domain.NormalizeCurrency(" gbp"))
}

func TestPolicyScored(t *testing.T) {
	p := domain.NewPolicy([]string{"vip"}, nil)
	for name, tc := range map[string]struct {
		app    domain.Application
		scored bool
		err    error
	}{
		"an ordinary customer is scored":    {domain.Application{CustomerID: "c-1"}, true, nil},
		"an exempt customer is not":         {domain.Application{CustomerID: "vip"}, false, nil},
		"a blank customer is invalid":       {domain.Application{CustomerID: " "}, false, domain.ErrInvalidApplication},
		"a negative amount is invalid":      {domain.Application{CustomerID: "c-1", MonthlyAmount: -1}, false, domain.ErrInvalidApplication},
		"no limits for the currency":        {domain.Application{CustomerID: "c-1", Currency: "USD"}, false, domain.ErrUnsupportedCurrency},
		"exempt does not excuse a currency": {domain.Application{CustomerID: "vip", Currency: "USD"}, false, domain.ErrUnsupportedCurrency},
	} {
		t.Run(name, func(t *testing.T) {
			scored, err := p.Scored(tc.app)
			assert.Equal(t, tc.scored, scored)
			if tc.err == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.err)
			}
		})
	}
}

func TestAssessmentWithoutBureau(t *testing.T) {
	reasons := []domain.Reason{domain.ReasonTenure24}
	approved := domain.Assessment{CustomerID: "c-1", Decision: domain.Approved, Score: 610, Reasons: reasons, RuleSet: domain.RuleSet}

	got := approved.WithoutBureau()
	assert.Equal(t, domain.Referred, got.Decision, "an approval becomes a referral")
	assert.Equal(t, []domain.Reason{domain.ReasonTenure24, domain.ReasonBureauUnavailable}, got.Reasons)
	assert.Equal(t, 610, got.Score)
	assert.Equal(t, []domain.Reason{domain.ReasonTenure24}, reasons, "the caller's reasons are not modified")
	assert.Len(t, approved.Reasons, 1)

	referred := domain.Assessment{Decision: domain.Referred, Reasons: []domain.Reason{domain.ReasonArrears}}.WithoutBureau()
	assert.Equal(t, domain.Referred, referred.Decision)
	assert.Equal(t, []domain.Reason{domain.ReasonArrears, domain.ReasonBureauUnavailable}, referred.Reasons)

	declined := domain.Assessment{Decision: domain.Declined, Reasons: []domain.Reason{domain.ReasonPriorDefaults}}.WithoutBureau()
	assert.Equal(t, domain.Declined, declined.Decision, "a decline of the facts at hand stands")
	assert.Equal(t, []domain.Reason{domain.ReasonPriorDefaults}, declined.Reasons)
}
