package domain_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/assurance/internal/core/domain"
)

func TestSLARules_DueDateComesFromSeverityAndType(t *testing.T) {
	rules := domain.DefaultSLARules()
	for _, c := range []struct {
		severity, ticketType string
		want                 time.Duration
	}{
		{domain.SeverityCritical, domain.TypeGeneral, 4 * time.Hour},
		{domain.SeverityMajor, domain.TypeGeneral, 8 * time.Hour},
		{domain.SeverityMajor, domain.TypeFulfilmentFallout, 4 * time.Hour},
		{domain.SeverityMinor, "anything", 72 * time.Hour},
		{domain.SeverityMinor, domain.TypeCreditReview, 24 * time.Hour},
	} {
		got, ok := rules.Duration(c.severity, c.ticketType)
		require.True(t, ok)
		assert.Equal(t, c.want, got, c.severity+"/"+c.ticketType)
	}
	_, ok := rules.Duration("unknown", domain.TypeGeneral)
	assert.False(t, ok)
}

func TestStartClock_SetsTheDueDateOfTheTicket(t *testing.T) {
	r, err := domain.FailedServiceOrder{ID: "so-1", ExternalID: "po-1"}.Request()
	require.NoError(t, err)
	tk := domain.NewTicket(r, now)

	tk.StartClock(domain.DefaultSLARules())

	require.NotNil(t, tk.ExpectedResolutionDate)
	assert.Equal(t, tk.CreatedAt.Add(4*time.Hour), *tk.ExpectedResolutionDate, "major fulfilment fallout: 4h")

	none := domain.NewTicket(r, now)
	none.StartClock(domain.SLARules{})
	assert.Nil(t, none.ExpectedResolutionDate, "no rule, no clock")
}

func TestParseSLARules(t *testing.T) {
	rules, err := domain.ParseSLARules("")
	require.NoError(t, err)
	assert.Equal(t, domain.DefaultSLARules(), rules)

	rules, err = domain.ParseSLARules(" major/*=90m, minor/creditReview=2s ,critical/custom=1h")
	require.NoError(t, err)
	d, _ := rules.Duration(domain.SeverityMajor, "x")
	assert.Equal(t, 90*time.Minute, d)
	d, _ = rules.Duration(domain.SeverityMinor, domain.TypeCreditReview)
	assert.Equal(t, 2*time.Second, d)
	d, _ = rules.Duration(domain.SeverityCritical, "custom")
	assert.Equal(t, time.Hour, d)
	d, _ = rules.Duration(domain.SeverityCritical, "other")
	assert.Equal(t, 4*time.Hour, d, "the rest keeps its default")

	for _, bad := range []string{"major=1h", "major/x", "bogus/x=1h", "major/=1h", "major/" + string(make([]byte, 65)) + "=1h", "major/x=soon", "major/x=0s", "major/x=-1h"} {
		_, err := domain.ParseSLARules(bad)
		assert.Error(t, err, bad)
	}
	assert.Equal(t, "critical/*=4h0m0s,major/*=8h0m0s,major/fulfilmentFallout=4h0m0s,minor/*=72h0m0s,minor/creditReview=24h0m0s", domain.DefaultSLARules().String())
}

func TestMarkBreached(t *testing.T) {
	due := now.Add(time.Hour).UTC()
	open := func(status string) domain.Ticket {
		return domain.Ticket{Status: status, ExpectedResolutionDate: &due}
	}
	later := due.Add(time.Second)

	for _, status := range []string{domain.StatusAcknowledged, domain.StatusInProgress} {
		tk := open(status)
		assert.False(t, tk.MarkBreached(due), "on the due date is not past it")
		require.True(t, tk.MarkBreached(later))
		require.NotNil(t, tk.SLABreachedAt)
		assert.Equal(t, later.UTC().Truncate(time.Microsecond), *tk.SLABreachedAt)
		assert.False(t, tk.MarkBreached(later.Add(time.Hour)), "marked once")
	}
	for _, status := range []string{domain.StatusResolved, domain.StatusClosed, domain.StatusCancelled} {
		tk := open(status)
		assert.False(t, tk.MarkBreached(later), status+" never breaches")
		assert.Nil(t, tk.SLABreachedAt)
	}
	noClock := domain.Ticket{Status: domain.StatusAcknowledged}
	assert.False(t, noClock.MarkBreached(later), "a ticket without a due date never breaches")
}
