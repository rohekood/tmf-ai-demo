package domain_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/credit-check/internal/core/domain"
)

var exNow = time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

func at(d time.Duration) *time.Time { t := exNow.Add(d); return &t }

func TestNewExemptionNormalisesAndDefaults(t *testing.T) {
	e, err := domain.NewExemption(" c-1 ", " gbp ", " VIP ", " op ", time.Time{}, nil, exNow)
	require.NoError(t, err)
	assert.Equal(t, domain.Exemption{CustomerID: "c-1", Currency: "GBP", Reason: "VIP", GrantedBy: "op", ValidFrom: exNow}, e)

	e, err = domain.NewExemption("c-1", "", "r", "op", exNow.Add(-time.Hour), at(time.Hour), exNow)
	require.NoError(t, err)
	assert.Equal(t, domain.AllCurrencies, e.Currency, "blank is every currency")
	e, err = domain.NewExemption("c-1", "all", "r", "op", time.Time{}, nil, exNow)
	require.NoError(t, err)
	assert.Equal(t, domain.AllCurrencies, e.Currency)
}

func TestNewExemptionRefusesWhatIsInvalid(t *testing.T) {
	long := strings.Repeat("x", 256)
	for name, c := range map[string]struct {
		customer, currency, reason, by string
		from                           time.Time
		until                          *time.Time
		want                           string
	}{
		"no customer":         {"", "EUR", "r", "op", exNow, nil, "customerId is required"},
		"blank customer":      {"  ", "EUR", "r", "op", exNow, nil, "customerId is required"},
		"long customer":       {long, "EUR", "r", "op", exNow, nil, "customerId is longer"},
		"two-letter currency": {"c", "EU", "r", "op", exNow, nil, "currency must be"},
		"digit currency":      {"c", "E1R", "r", "op", exNow, nil, "currency must be"},
		"lower-case garbage":  {"c", "€€€", "r", "op", exNow, nil, "currency must be"},
		"no reason":           {"c", "EUR", " ", "op", exNow, nil, "reason is required"},
		"long reason":         {"c", "EUR", strings.Repeat("r", domain.MaxReasonLength+1), "op", exNow, nil, "reason is longer"},
		"no grantor":          {"c", "EUR", "r", "", exNow, nil, "grantor is required"},
		"until before from":   {"c", "EUR", "r", "op", exNow, at(-time.Hour), "validUntil must be after validFrom"},
		"until equals from":   {"c", "EUR", "r", "op", exNow, at(0), "validUntil must be after validFrom"},
		"window over":         {"c", "EUR", "r", "op", exNow.Add(-2 * time.Hour), at(-time.Hour), "already in the past"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := domain.NewExemption(c.customer, c.currency, c.reason, c.by, c.from, c.until, exNow)
			require.ErrorIs(t, err, domain.ErrInvalidExemption)
			assert.Contains(t, err.Error(), c.want)
		})
	}
	// The limits themselves are valid.
	_, err := domain.NewExemption(strings.Repeat("x", 255), "EUR", strings.Repeat("r", domain.MaxReasonLength), "op", exNow, at(time.Nanosecond), exNow)
	require.NoError(t, err)
}

func TestExemptionStatusAndWindowBoundaries(t *testing.T) {
	revoked := exNow.Add(-time.Minute)
	for name, c := range map[string]struct {
		e    domain.Exemption
		want domain.ExemptionStatus
	}{
		"open window":             {domain.Exemption{ValidFrom: exNow.Add(-time.Hour)}, domain.ExemptionActive},
		"opens exactly now":       {domain.Exemption{ValidFrom: exNow}, domain.ExemptionActive},
		"opens a moment later":    {domain.Exemption{ValidFrom: exNow.Add(time.Nanosecond)}, domain.ExemptionScheduled},
		"closes a moment later":   {domain.Exemption{ValidFrom: exNow.Add(-time.Hour), ValidUntil: at(time.Nanosecond)}, domain.ExemptionActive},
		"closes exactly now":      {domain.Exemption{ValidFrom: exNow.Add(-time.Hour), ValidUntil: at(0)}, domain.ExemptionExpired},
		"closed":                  {domain.Exemption{ValidFrom: exNow.Add(-time.Hour), ValidUntil: at(-time.Second)}, domain.ExemptionExpired},
		"revoked in its window":   {domain.Exemption{ValidFrom: exNow.Add(-time.Hour), RevokedAt: &revoked}, domain.ExemptionRevoked},
		"revoked before it opens": {domain.Exemption{ValidFrom: exNow.Add(time.Hour), RevokedAt: &revoked}, domain.ExemptionRevoked},
	} {
		t.Run(name, func(t *testing.T) { assert.Equal(t, c.want, c.e.StatusAt(exNow)) })
	}
}

func TestExemptionCoversTheCustomerAndCurrency(t *testing.T) {
	gbp := domain.Exemption{CustomerID: "c-1", Currency: "GBP", ValidFrom: exNow.Add(-time.Hour)}
	all := domain.Exemption{CustomerID: "c-1", Currency: domain.AllCurrencies, ValidFrom: exNow.Add(-time.Hour)}
	assert.True(t, gbp.Covers("c-1", "GBP", exNow))
	assert.True(t, gbp.Covers("c-1", " gbp", exNow))
	assert.False(t, gbp.Covers("c-1", "EUR", exNow))
	assert.False(t, gbp.Covers("c-1", "", exNow), "blank is EUR")
	assert.False(t, gbp.Covers("c-2", "GBP", exNow))
	assert.True(t, all.Covers("c-1", "USD", exNow))
	assert.False(t, all.Covers("c-2", "USD", exNow))
	revoked := exNow
	all.RevokedAt = &revoked
	assert.False(t, all.Covers("c-1", "EUR", exNow))

	assert.False(t, domain.AnyCovers(nil, "c-1", "EUR", exNow))
	assert.True(t, domain.AnyCovers([]domain.Exemption{all, gbp}, "c-1", "GBP", exNow))
	assert.False(t, domain.AnyCovers([]domain.Exemption{all, gbp}, "c-1", "EUR", exNow))
}

const (
	canonUpper = "0A1B2C3D-0000-4000-8000-ABCDEF012345"
	canonLower = "0a1b2c3d-0000-4000-8000-abcdef012345"
)

func TestCanonicalCustomerID(t *testing.T) {
	assert.Equal(t, canonLower, domain.CanonicalCustomerID(" "+canonUpper+" "))
	assert.Equal(t, canonLower, domain.CanonicalCustomerID("{"+canonUpper+"}"))
	assert.Equal(t, canonLower, domain.CanonicalCustomerID("urn:uuid:"+canonUpper))
	assert.Equal(t, "0a1b2c3d-0000-4000-80ab-cdef01234500", domain.CanonicalCustomerID("0A1B2C3D0000400080ABCDEF01234500"))
	assert.Equal(t, "Customer-ABC", domain.CanonicalCustomerID(" Customer-ABC "), "an id that is not a uuid is only trimmed")
	assert.Empty(t, domain.CanonicalCustomerID("  "))
}

func TestExemptionIsKeptAndMatchedUnderTheCanonicalCustomerID(t *testing.T) {
	e, err := domain.NewExemption(canonUpper, "ALL", "VIP", "op", time.Time{}, nil, exNow)
	require.NoError(t, err)
	assert.Equal(t, canonLower, e.CustomerID)
	assert.True(t, e.Covers(canonUpper, "EUR", exNow))
	assert.True(t, e.Covers(canonLower, "EUR", exNow))
	assert.False(t, e.Covers("other", "EUR", exNow))
}

func TestPolicyStandInListMatchesAnyFormOfAUUID(t *testing.T) {
	p := mustPolicy([]string{canonUpper}, nil)
	for _, id := range []string{canonUpper, canonLower} {
		scored, err := p.Scored(domain.Application{CustomerID: id, MonthlyAmount: 1, Currency: "EUR"})
		require.NoError(t, err)
		assert.False(t, scored, id)
		out, err := p.Assess(domain.Application{CustomerID: id, MonthlyAmount: 1, Currency: "EUR"})
		require.NoError(t, err)
		assert.Equal(t, []domain.Reason{domain.ReasonExempt}, out.Reasons, id)
	}
}
