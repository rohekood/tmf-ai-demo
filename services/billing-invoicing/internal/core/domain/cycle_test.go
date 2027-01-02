package domain_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"tmf/services/billing-invoicing/internal/core/domain"
)

func TestCyclePeriod_IsTheMonthThatEndedAndIsDueFromTheCycleDay(t *testing.T) {
	at := func(y int, m time.Month, d, h int) time.Time { return time.Date(y, m, d, h, 0, 0, 0, time.UTC) }
	for name, c := range map[string]struct {
		now    time.Time
		day    int
		period string
		due    bool
	}{
		"the first, at midnight":       {at(2027, 1, 1, 0), 1, "2026-12", true},
		"the end of the month":         {at(2027, 1, 31, 23), 1, "2026-12", true},
		"before the cycle day":         {at(2027, 3, 4, 23), 5, "2027-02", false},
		"on the cycle day":             {at(2027, 3, 5, 0), 5, "2027-02", true},
		"after the cycle day":          {at(2027, 3, 20, 12), 5, "2027-02", true},
		"across a year":                {at(2027, 1, 15, 0), 15, "2026-12", true},
		"the last day possible":        {at(2027, 2, 28, 0), 28, "2027-01", true},
		"another zone is read in UTC":  {time.Date(2027, 3, 5, 0, 30, 0, 0, time.FixedZone("x", 3600)), 5, "2027-02", false},
		"a zone ahead at the boundary": {time.Date(2027, 1, 1, 1, 0, 0, 0, time.FixedZone("x", 2*3600)), 1, "2026-11", true},
	} {
		period, due := domain.CyclePeriod(c.now, c.day)
		assert.Equal(t, c.period, period, name)
		assert.Equal(t, c.due, due, name)
	}
}

func TestValidateCycleDay(t *testing.T) {
	assert.NoError(t, domain.ValidateCycleDay(domain.DefaultCycleDay))
	assert.NoError(t, domain.ValidateCycleDay(domain.MaxCycleDay))
	for _, d := range []int{-1, 0, 29, 31} {
		assert.ErrorContains(t, domain.ValidateCycleDay(d), "from 1 to 28", "day %d", d)
	}
}

func TestHeldTransient(t *testing.T) {
	assert.True(t, domain.HeldTransient(domain.HeldOrderNotRecorded))
	assert.True(t, domain.HeldTransient(domain.HeldPaymentNotFound))
	assert.False(t, domain.HeldTransient(domain.HeldTaxRateUnknown))
	assert.False(t, domain.HeldTransient(domain.HeldProductTerminated))
}
