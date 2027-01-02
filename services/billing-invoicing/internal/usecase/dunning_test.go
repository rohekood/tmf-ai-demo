package usecase

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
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
	pages    []string                       // the afterBillID of every OpenCases call
}

func (f *fakeDunning) err(name string) error { return f.fail[name] }

func (f *fakeDunning) NewOverdue(_ context.Context, before time.Time, limit int) ([]domain.DunningCase, error) {
	var out []domain.DunningCase
	for _, c := range f.cases {
		if c.State == "" && !c.BillDate.After(before) && c.AmountDue > 0 {
			out = append(out, *c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].BillID < out[j].BillID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, f.err("NewOverdue")
}

func (f *fakeDunning) OpenCases(_ context.Context, after string, limit int) ([]domain.DunningCase, error) {
	f.pages = append(f.pages, after)
	var out []domain.DunningCase
	for _, c := range f.cases {
		if c.BillID > after && (c.State == domain.DunningOverdue || (c.State == domain.DunningResolved && c.AmountDue > 0)) {
			out = append(out, *c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].BillID < out[j].BillID })
	if len(out) > limit {
		out = out[:limit]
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

func (s staleOpen) OpenCases(_ context.Context, after string, _ int) ([]domain.DunningCase, error) {
	if after != "" {
		return nil, nil
	}
	return s.open, nil
}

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

func TestDunningPass_OpenCasesAreReadAPageAtATimeAndEveryCaseIsWorked(t *testing.T) {
	r := newDunningRig()
	for _, id := range []string{"b2", "b3", "b4", "b5"} {
		r.dun.cases[id] = &domain.DunningCase{
			DunningRecord: domain.DunningRecord{BillID: id, BillingAccountID: "c1", State: domain.DunningOverdue, OverdueAt: now}, Currency: "EUR", BillDate: now, AmountDue: 1200,
		}
	}
	r.dun.cases["b1"].State, r.dun.cases["b1"].OverdueAt = domain.DunningOverdue, now
	r.svc.dunPage = 2
	assert.Equal(t, 5, r.pass(t, 3), "the first reminder of all five cases, though no page holds them all")
	assert.Equal(t, []string{"", "b2", "b4"}, r.dun.pages, "each page starts after the last bill of the one before: 2, 2 and 1 cases")
	for _, id := range []string{"b1", "b2", "b3", "b4", "b5"} {
		assert.Equal(t, 1, r.dun.cases[id].RemindersSent, id)
	}

	r.dun.pages = nil
	r.svc.dunPage = 5
	r.pass(t, 3)
	assert.Equal(t, []string{"", "b5"}, r.dun.pages, "a full last page is followed by one more read, which is empty")
}

func TestDunningPass_ABillRecordedOverdueByAPassIsFirstWorkedByTheNextOne(t *testing.T) {
	r := newDunningRig()
	assert.Equal(t, 1, r.pass(t, 40), "40 days on, the bill is recorded as overdue: no reminder or suspension in the same pass")
	assert.Equal(t, []string{domain.DunningEventOverdue}, r.pub.kinds())
	assert.Equal(t, 1, r.pass(t, 40), "the next pass works it by the schedule: the latest reminder due")
	assert.Equal(t, []string{domain.DunningEventOverdue, domain.DunningEventReminder}, r.pub.kinds()[:2])
}

// logged collects the records of the default logger while a test runs.
type logged struct {
	mu      sync.Mutex
	records []slog.Record
}

func (l *logged) Enabled(context.Context, slog.Level) bool { return true }
func (l *logged) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.records = append(l.records, r)
	return nil
}
func (l *logged) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *logged) WithGroup(string) slog.Handler      { return l }

func captureLogs(t *testing.T) *logged {
	t.Helper()
	l := &logged{}
	prev := slog.Default()
	slog.SetDefault(slog.New(l))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return l
}

func (l *logged) failures() (msgs []string, counts []int64) {
	for _, r := range l.records {
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "consecutiveFailures" {
				msgs, counts = append(msgs, r.Message), append(counts, a.Value.Int64())
			}
			return true
		})
	}
	return msgs, counts
}

func TestDunningPass_ABillWhoseStepKeepsFailingIsReportedAsStuckUntilItMoves(t *testing.T) {
	logs := captureLogs(t)
	r := newDunningRig()
	r.dun.fail["StartDunning"] = errors.New("db down")
	for range stuckAfter + 1 {
		assert.Zero(t, r.pass(t, 20))
	}
	msgs, counts := logs.failures()
	assert.Equal(t, []int64{1, 2, 3, 4}, counts, "the failures in a row are counted per bill")
	assert.Equal(t, "dunning step failed: the next pass tries again", msgs[0])
	assert.Equal(t, "dunning is stuck on a bill: its step keeps failing", msgs[stuckAfter-1], "from stuckAfter in a row it is a stuck bill")
	assert.Equal(t, msgs[stuckAfter-1], msgs[stuckAfter])

	delete(r.dun.fail, "StartDunning")
	assert.Equal(t, 1, r.pass(t, 20), "it moves again")
	r.dun.fail["Resolve"], r.dun.cases["b1"].AmountDue = errors.New("db down"), 0
	r.pass(t, 20)
	_, counts = logs.failures()
	assert.Equal(t, int64(1), counts[len(counts)-1], "the count started again after the bill moved")
	assert.Len(t, r.svc.failing, 1)

	delete(r.dun.fail, "Resolve")
	assert.Equal(t, 1, r.pass(t, 20))
	assert.Empty(t, r.svc.failing, "a bill that moved is not remembered")
}

func TestDunningPass_ABillThatLeavesTheOpenSetIsForgottenByTheFailureCounter(t *testing.T) {
	r := newDunningRig()
	r.dun.fail["StartDunning"] = errors.New("db down")
	r.pass(t, 20)
	assert.Len(t, r.svc.failing, 1, "the failing bill is counted")

	// The bill is paid out of band before it is ever recorded: it is in no set any more.
	delete(r.dun.fail, "StartDunning")
	r.dun.cases["b1"].AmountDue = 0
	r.pass(t, 20)
	assert.Empty(t, r.svc.failing, "a bill no pass sees any more is not remembered")
}

func TestDunningPass_AFailingOpenBillIsKeptWhileItStaysOpenAndForgottenWhenItLeaves(t *testing.T) {
	r := newDunningRig()
	assert.Equal(t, 1, r.pass(t, 20))
	r.dun.fail["RecordReminder"] = errors.New("db down")
	r.pass(t, 20)
	assert.Equal(t, 1, r.svc.failing["b1"], "still open: its count stays")
	r.dun.cases["b1"].State, r.dun.cases["b1"].AmountDue = domain.DunningResolved, 0
	r.pass(t, 20)
	assert.Empty(t, r.svc.failing, "left the open set")
}

// A fresh overdue bill beyond the NewOverdue batch of a pass is not seen by it, so forgetUnseen drops
// its failure count and it starts again at 1 once the batch reaches it. The count is a log-only alert
// (no retry is stopped); this pins that a bill alternating between inside and beyond the batch does
// not accumulate towards stuckAfter.
func TestDunningPass_AFreshBillBeyondTheBatchStartsItsFailureCountAgain(t *testing.T) {
	logs := captureLogs(t)
	r := newDunningRig()
	r.svc.batch = 1
	r.dun.fail["StartDunning"] = errors.New("db down")
	r.pass(t, 20)
	assert.Equal(t, 1, r.svc.failing["b1"], "inside the batch: counted")

	// b0 sorts first, so it takes the only place of the batch and b1 is beyond it.
	r.dun.cases["b0"] = &domain.DunningCase{DunningRecord: domain.DunningRecord{BillID: "b0", BillingAccountID: "c1"}, Currency: "EUR", BillDate: now, AmountDue: 1200}
	r.pass(t, 20)
	assert.NotContains(t, r.svc.failing, "b1", "beyond the batch: not seen, so forgotten")
	assert.Equal(t, 1, r.svc.failing["b0"])

	// b0 is paid: b1 is inside the batch again and counts from 1, not 2.
	r.dun.cases["b0"].AmountDue = 0
	r.pass(t, 20)
	assert.Equal(t, 1, r.svc.failing["b1"])
	_, counts := logs.failures()
	assert.Equal(t, []int64{1, 1, 1}, counts, "b1, b0, b1: no bill reached 2")
}

// The open cases are paged by bill id and the scan runs to the end of the open set, so no case is
// ever left out. A per-pass cap on that work would leave the later bill ids starved; it must order
// and page by (overdue_at, bill_id) with an index instead (decision of
// real-dunning-overdue-bills-followups-followups). This guard fails when a pass stops short of the
// end of the open set, so a cap cannot land without that change.
func TestDunningPass_TheOpenCasesScanIsNotCappedPerPass(t *testing.T) {
	r := newDunningRig()
	for i := range 30 {
		id := "b" + string(rune('a'+i/10)) + string(rune('0'+i%10))
		r.dun.cases[id] = &domain.DunningCase{
			DunningRecord: domain.DunningRecord{BillID: id, BillingAccountID: "c1", State: domain.DunningOverdue, OverdueAt: now}, Currency: "EUR", BillDate: now, AmountDue: 1200,
		}
	}
	r.svc.dunPage = 2
	assert.Equal(t, 30, r.pass(t, 3), "every open case is worked in one pass, however many pages it takes")
	assert.Len(t, r.dun.pages, 16, "15 full pages and one empty read")
}
