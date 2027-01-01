package domain_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"tmf/services/billing-invoicing/internal/core/domain"
)

var day0 = time.Date(2027, 1, 10, 9, 0, 0, 0, time.UTC)

func days(n int) time.Duration { return time.Duration(n) * 24 * time.Hour }

func TestDunningPolicy_DefaultIsValidAndItsDatesFollowFromTheBillDate(t *testing.T) {
	p := domain.DefaultDunningPolicy()
	assert.NoError(t, p.Validate())
	assert.Equal(t, day0.Add(days(14)), p.DueDate(day0), "the due date (TMF678 paymentDueDate) is the bill date plus the terms")
	assert.Equal(t, day0.Add(days(17)), p.OverdueAt(day0), "overdue = bill date + terms (the due date, TMF678 paymentDueDate) + grace")
	assert.Equal(t, day0, p.BilledBefore(day0.Add(days(17))), "a bill of exactly that age is overdue, a later one is not")
}

func TestDunningPolicy_ValidateRefusesASchedulethatCannotWork(t *testing.T) {
	for name, p := range map[string]domain.DunningPolicy{
		"negative terms":       {PaymentTermsDays: -1},
		"negative grace":       {GraceDays: -1},
		"absurd suspension":    {SuspendAfterDays: 4000},
		"negative minimum":     {SuspendMinAmount: -1},
		"zero reminder":        {ReminderDays: []int{0}},
		"descending reminders": {ReminderDays: []int{10, 3}},
		"repeated reminders":   {ReminderDays: []int{3, 3}},
		"absurd reminder":      {ReminderDays: []int{4000}},
	} {
		assert.Error(t, p.Validate(), name)
	}
	assert.NoError(t, domain.DunningPolicy{}.Validate(), "no reminders and no suspension is a schedule")
}

func overdue(amount int64, sent int) domain.DunningCase {
	return domain.DunningCase{
		DunningRecord: domain.DunningRecord{BillID: "b1", BillingAccountID: "c1", State: domain.DunningOverdue, OverdueAt: day0, RemindersSent: sent},
		Currency:      "EUR", AmountDue: amount,
	}
}

func kinds(steps []domain.DunningStep) []string {
	var out []string
	for _, s := range steps {
		out = append(out, s.Kind)
	}
	return out
}

func TestDunningPolicy_Plan(t *testing.T) {
	p := domain.DefaultDunningPolicy() // reminders at +3 and +10, suspension at +30
	suspended := overdue(500, 2)
	suspended.SuspensionRequestedAt = day0.Add(days(30))
	resolved := overdue(0, 0)
	resolved.State, resolved.ResolvedAt = domain.DunningResolved, day0
	due := resolved
	due.AmountDue = 100
	minimum := domain.DunningPolicy{SuspendAfterDays: 30, SuspendMinAmount: 1000}

	for name, tc := range map[string]struct {
		policy domain.DunningPolicy
		c      domain.DunningCase
		at     time.Duration
		want   []domain.DunningStep
	}{
		"nothing is due yet":             {p, overdue(500, 0), days(2), nil},
		"first reminder at +3":           {p, overdue(500, 0), days(3), []domain.DunningStep{{Kind: domain.StepRemind, Reminder: 1}}},
		"the same reminder is not again": {p, overdue(500, 1), days(9), nil},
		"second reminder at +10":         {p, overdue(500, 1), days(10), []domain.DunningStep{{Kind: domain.StepRemind, Reminder: 2}}},
		"a long pause sends the latest":  {p, overdue(500, 0), days(12), []domain.DunningStep{{Kind: domain.StepRemind, Reminder: 2}}},
		"suspension at +30":              {p, overdue(500, 2), days(30), []domain.DunningStep{{Kind: domain.StepSuspend}}},
		"reminder and suspension":        {p, overdue(500, 1), days(30), []domain.DunningStep{{Kind: domain.StepRemind, Reminder: 2}, {Kind: domain.StepSuspend}}},
		"suspension once":                {p, suspended, days(40), nil},
		"suspension never when 0":        {domain.DunningPolicy{}, overdue(500, 0), days(400), nil},
		"below the minimum no suspend":   {minimum, overdue(999, 0), days(40), nil},
		"at the minimum suspend":         {minimum, overdue(1000, 0), days(40), []domain.DunningStep{{Kind: domain.StepSuspend}}},
		"paid: resolve":                  {p, overdue(0, 1), days(5), []domain.DunningStep{{Kind: domain.StepResolve}}},
		"credited: resolve":              {p, overdue(-5, 0), days(5), []domain.DunningStep{{Kind: domain.StepResolve}}},
		"resolved and paid: nothing":     {p, resolved, days(5), nil},
		"resolved but due again":         {p, due, days(5), []domain.DunningStep{{Kind: domain.StepReopen}}},
		"no record: not planned":         {p, domain.DunningCase{AmountDue: 5}, days(5), nil},
	} {
		assert.Equal(t, tc.want, tc.policy.Plan(tc.c, day0.Add(tc.at)), name)
	}
	assert.Equal(t, []string{domain.StepRemind, domain.StepSuspend}, kinds(p.Plan(overdue(500, 0), day0.Add(days(31)))))
}

func TestDunningCase_Event(t *testing.T) {
	c := overdue(-50, 0)
	c.SuspensionRequestedAt = day0
	e := c.Event(domain.DunningEventResolved, day0.Add(days(5)+time.Hour))
	assert.Equal(t, domain.DunningEvent{
		Kind: domain.DunningEventResolved, BillID: "b1", BillingAccountID: "c1", Currency: "EUR", AmountDue: 0, OverdueAt: day0,
		DaysOverdue: 5, SuspensionRequested: true, OccurredAt: day0.Add(days(5) + time.Hour),
	}, e, "the amount is never negative and a partial day is not counted")
	assert.Zero(t, c.Event(domain.DunningEventOverdue, day0.Add(-days(1))).DaysOverdue, "never negative")
}
