package usecase

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/billing-invoicing/internal/core/domain"
)

// fakeDunning is the dunning store with the guards of the repository: a move applies only from the
// state (and count) it names, and says whether it did.
type fakeDunning struct {
	cases    map[string]*domain.DunningCase // by bill
	fail     map[string]error               // a method name that fails
	lostRace bool                           // StartDunning answers "someone else did"
}

func (f *fakeDunning) err(name string) error { return f.fail[name] }

func (f *fakeDunning) NewOverdue(_ context.Context, before time.Time, limit int) ([]domain.DunningCase, error) {
	var out []domain.DunningCase
	for _, c := range f.cases {
		if c.State == "" && !c.BillDate.After(before) && c.AmountDue > 0 && len(out) < limit {
			out = append(out, *c)
		}
	}
	return out, f.err("NewOverdue")
}

func (f *fakeDunning) OpenCases(context.Context) ([]domain.DunningCase, error) {
	var out []domain.DunningCase
	for _, c := range f.cases {
		if c.State == domain.DunningOverdue || (c.State == domain.DunningResolved && c.AmountDue > 0) {
			out = append(out, *c)
		}
	}
	return out, f.err("OpenCases")
}

func (f *fakeDunning) StartDunning(_ context.Context, c domain.DunningCase, _ time.Time) (bool, error) {
	if f.lostRace || f.err("StartDunning") != nil {
		return false, f.err("StartDunning")
	}
	f.cases[c.BillID].State, f.cases[c.BillID].OverdueAt = domain.DunningOverdue, c.OverdueAt
	return true, nil
}

func (f *fakeDunning) Reopen(_ context.Context, id string, _ time.Time) (bool, error) {
	c := f.cases[id]
	if f.err("Reopen") != nil || c.State != domain.DunningResolved {
		return false, f.err("Reopen")
	}
	c.State, c.ResolvedAt, c.SuspensionRequestedAt = domain.DunningOverdue, time.Time{}, time.Time{}
	return true, nil
}

func (f *fakeDunning) Resolve(_ context.Context, account, id string, at time.Time) (bool, int, error) {
	c := f.cases[id]
	if f.err("Resolve") != nil || c.State != domain.DunningOverdue {
		return false, 0, f.err("Resolve")
	}
	c.State, c.ResolvedAt = domain.DunningResolved, at
	n := 0
	for _, o := range f.cases {
		if o.BillingAccountID == account && o.State == domain.DunningOverdue {
			n++
		}
	}
	return true, n, nil
}

func (f *fakeDunning) RecordReminder(_ context.Context, id string, sent, number int, at time.Time) (bool, error) {
	c := f.cases[id]
	if f.err("RecordReminder") != nil || c.State != domain.DunningOverdue || c.RemindersSent != sent {
		return false, f.err("RecordReminder")
	}
	c.RemindersSent, c.LastReminderAt = number, at
	return true, nil
}

func (f *fakeDunning) RequestSuspension(_ context.Context, id string, at time.Time) (bool, error) {
	c := f.cases[id]
	if f.err("RequestSuspension") != nil || c.State != domain.DunningOverdue || !c.SuspensionRequestedAt.IsZero() {
		return false, f.err("RequestSuspension")
	}
	c.SuspensionRequestedAt = at
	return true, nil
}

// fakeDunningPub records the events and whether each was inside the transaction.
type fakeDunningPub struct {
	events []domain.DunningEvent
	inTx   []bool
	err    error
	txRef  *bool
}

func (f *fakeDunningPub) PublishDunning(_ context.Context, e domain.DunningEvent) error {
	f.events = append(f.events, e)
	f.inTx = append(f.inTx, *f.txRef)
	return f.err
}

func (f *fakeDunningPub) kinds() []string {
	var out []string
	for _, e := range f.events {
		out = append(out, e.Kind)
	}
	return out
}

type dunningRig struct {
	svc *Service
	dun *fakeDunning
	pub *fakeDunningPub
	at  time.Time
}

// newDunningRig has a bill of account c1 issued at `now`, owing 12.00, and the default schedule
// (overdue after 17 days, reminders at +3 and +10, suspension at +30).
func newDunningRig() *dunningRig {
	var inTx bool
	billed := now
	r := &dunningRig{
		dun: &fakeDunning{cases: map[string]*domain.DunningCase{"b1": {
			DunningRecord: domain.DunningRecord{BillID: "b1", BillingAccountID: "c1"}, Currency: "EUR", BillDate: billed, AmountDue: 1200,
		}}, fail: map[string]error{}},
		pub: &fakeDunningPub{txRef: &inTx}, at: now,
	}
	r.svc = New(nil, fakeTM{inTx: &inTx}, nil, nil, nil).WithDunning(domain.DefaultDunningPolicy(), r.dun, r.pub)
	r.svc.now = func() time.Time { return r.at }
	return r
}

func (r *dunningRig) pass(t *testing.T, afterDays int) int {
	t.Helper()
	r.at = now.Add(time.Duration(afterDays) * 24 * time.Hour)
	n, err := r.svc.DunningPass(context.Background())
	require.NoError(t, err)
	return n
}

func TestDunningPass_AnUnpaidBillGoesThroughTheScheduleOnceEach(t *testing.T) {
	r := newDunningRig()
	assert.Zero(t, r.pass(t, 16), "not overdue before the due date plus the grace")
	assert.Empty(t, r.pub.events)

	assert.Equal(t, 1, r.pass(t, 17), "overdue at 14 + 3 days")
	assert.Equal(t, []string{domain.DunningEventOverdue}, r.pub.kinds())
	assert.Equal(t, now.Add(17*24*time.Hour), r.pub.events[0].OverdueAt, "overdue since the schedule says, not since the pass noticed")
	assert.Zero(t, r.pass(t, 18), "a second pass repeats nothing")

	assert.Equal(t, 1, r.pass(t, 21))
	assert.Equal(t, 1, r.pub.events[1].ReminderNumber)
	assert.Zero(t, r.pass(t, 22))
	assert.Equal(t, 1, r.pass(t, 28))
	assert.Equal(t, 2, r.pub.events[2].ReminderNumber)

	assert.Equal(t, 1, r.pass(t, 47))
	assert.Equal(t, domain.DunningEventSuspension, r.pub.events[3].Kind)
	assert.Equal(t, 30, r.pub.events[3].DaysOverdue)
	assert.Equal(t, int64(1200), r.pub.events[3].AmountDue)
	assert.Zero(t, r.pass(t, 60), "the suspension is asked for once")
	for _, in := range r.pub.inTx {
		assert.True(t, in, "an event is recorded in the transaction of the change it announces")
	}
}

func TestDunningPass_PayingResolvesAndTellsWhetherASuspensionWasAskedFor(t *testing.T) {
	r := newDunningRig()
	r.dun.cases["b2"] = &domain.DunningCase{DunningRecord: domain.DunningRecord{BillID: "b2", BillingAccountID: "c1"}, Currency: "EUR", BillDate: now, AmountDue: 300}
	r.pass(t, 47) // records both as overdue
	r.pass(t, 47) // and asks for the suspension of both
	r.pub.events = nil

	r.dun.cases["b1"].AmountDue = 0
	assert.Equal(t, 1, r.pass(t, 48))
	require.Len(t, r.pub.events, 1)
	e := r.pub.events[0]
	assert.Equal(t, domain.DunningEventResolved, e.Kind)
	assert.True(t, e.SuspensionRequested, "the consumer is told a suspension was asked for it")
	assert.Equal(t, 1, e.RemainingOverdueBills, "b2 is still overdue: the consumer must not lift the suspension")
	assert.Zero(t, r.pass(t, 49), "resolved once")
}

func TestDunningPass_AReversedPaymentReopensTheBillAndASuspensionCanBeAskedAgain(t *testing.T) {
	r := newDunningRig()
	r.pass(t, 47)
	r.pass(t, 47)
	r.dun.cases["b1"].AmountDue = 0
	r.pass(t, 48)
	r.pub.events = nil

	r.dun.cases["b1"].AmountDue = 1200
	assert.Equal(t, 1, r.pass(t, 49))
	assert.Equal(t, []string{domain.DunningEventOverdue}, r.pub.kinds(), "overdue again")
	assert.True(t, r.dun.cases["b1"].SuspensionRequestedAt.IsZero())
	assert.Equal(t, 1, r.pass(t, 50), "and the long-overdue bill is suspended for again; its reminders are not sent twice")
	assert.Equal(t, []string{domain.DunningEventOverdue, domain.DunningEventSuspension}, r.pub.kinds())
}

func TestDunningPass_AReplicaThatLostTheRaceChangesAndPublishesNothing(t *testing.T) {
	r := newDunningRig()
	r.dun.lostRace = true
	assert.Zero(t, r.pass(t, 20))
	assert.Empty(t, r.pub.events)

	r = newDunningRig()
	r.pass(t, 17)
	c := r.dun.cases["b1"]
	c.RemindersSent = 1 // another replica sent reminder 1 after this one read the case
	open := *c
	open.RemindersSent = 0
	r.svc.dun = staleOpen{r.dun, []domain.DunningCase{open}}
	assert.Zero(t, r.pass(t, 21), "the compare-and-swap on the count refuses the second reminder")
	assert.Equal(t, []string{domain.DunningEventOverdue}, r.pub.kinds())
}

// staleOpen answers OpenCases with a case another replica has moved on since.
type staleOpen struct {
	*fakeDunning
	open []domain.DunningCase
}

func (s staleOpen) OpenCases(context.Context) ([]domain.DunningCase, error) { return s.open, nil }

func TestDunningPass_FailuresAreReportedOrLoggedAndRetriedByTheNextPass(t *testing.T) {
	boom := errors.New("db down")
	for _, name := range []string{"NewOverdue", "OpenCases"} {
		r := newDunningRig()
		r.dun.fail[name] = boom
		r.at = now.Add(20 * 24 * time.Hour)
		_, err := r.svc.DunningPass(context.Background())
		assert.ErrorIs(t, err, boom, name)
	}

	// A step that fails is logged, counts as nothing and is tried again: every step kind.
	overdueAt17 := func(r *dunningRig) { r.pass(t, 17) }
	for name, tc := range map[string]struct {
		prepare func(r *dunningRig)
		at      int
	}{
		"StartDunning":      {func(*dunningRig) {}, 20},
		"RecordReminder":    {overdueAt17, 21},
		"RequestSuspension": {func(r *dunningRig) { overdueAt17(r); r.dun.cases["b1"].RemindersSent = 2 }, 47},
		"Resolve":           {func(r *dunningRig) { overdueAt17(r); r.dun.cases["b1"].AmountDue = 0 }, 21},
		"Reopen": {func(r *dunningRig) {
			overdueAt17(r)
			r.dun.cases["b1"].State, r.dun.cases["b1"].ResolvedAt = domain.DunningResolved, now
		}, 21},
	} {
		r := newDunningRig()
		tc.prepare(r)
		r.dun.fail[name] = boom
		r.at = now.Add(time.Duration(tc.at) * 24 * time.Hour)
		n, err := r.svc.DunningPass(context.Background())
		require.NoError(t, err, name)
		assert.Zero(t, n, name)
		delete(r.dun.fail, name)
		n, err = r.svc.DunningPass(context.Background())
		require.NoError(t, err, name)
		assert.Equal(t, 1, n, name+": the next pass does it")
	}
}

func TestDunningPass_APublishFailureRollsTheStepBack(t *testing.T) {
	r := newDunningRig()
	r.pub.err = errors.New("outbox down")
	r.at = now.Add(20 * 24 * time.Hour)
	n, err := r.svc.DunningPass(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n, "a step whose event could not be recorded is not counted (the transaction rolls back)")
}
