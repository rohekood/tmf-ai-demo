package usecase

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/billing-invoicing/internal/core/domain"
)

// cycleNow is the 2nd of January 2027: the cycle of December 2026 is due from the 1st.
var cycleNow = time.Date(2027, 1, 2, 3, 0, 0, 0, time.UTC)

// ledgerRepo is a repository that keeps what a run stores, like the database does: the bills of an
// account and period, the charges on a bill, and the cycle runs. Whatever is not about that is the
// embedded fake's.
type ledgerRepo struct {
	fakeRepo
	known      []string
	bills      map[string][]domain.Bill // "account/period" -> bills
	onBill     map[string]bool
	cycleRuns  map[string]string // "account/period" -> state
	runBills   map[string]int
	recordErr  error
	accountErr error
	pages      [][2]string // (period, after) of each CycleAccounts call
	limits     []int
}

func newLedger(accounts ...string) *ledgerRepo {
	return &ledgerRepo{known: accounts, bills: map[string][]domain.Bill{}, onBill: map[string]bool{}, cycleRuns: map[string]string{}, runBills: map[string]int{}}
}

func (l *ledgerRepo) BillsOfPeriod(_ context.Context, account, period string) ([]domain.Bill, error) {
	return l.bills[account+"/"+period], nil
}
func (l *ledgerRepo) BilledCharges(context.Context, []string) (map[string]bool, error) {
	return l.onBill, nil
}
func (l *ledgerRepo) CreateBills(_ context.Context, bills []domain.Bill) error {
	for _, b := range bills {
		l.bills[b.BillingAccountID+"/"+b.Period] = append(l.bills[b.BillingAccountID+"/"+b.Period], b)
		for _, ln := range b.Lines {
			l.onBill[ln.ChargeID] = true
		}
	}
	return nil
}

func (l *ledgerRepo) CycleAccounts(_ context.Context, period, after string, limit int) ([]string, error) {
	l.pages = append(l.pages, [2]string{period, after})
	l.limits = append(l.limits, limit)
	if l.accountErr != nil {
		return nil, l.accountErr
	}
	var out []string
	for _, id := range sortedCopy(l.known) {
		if _, done := l.cycleRuns[id+"/"+period]; !done && id > after && len(out) < limit {
			out = append(out, id)
		}
	}
	return out, nil
}

func (l *ledgerRepo) RecordCycleRun(_ context.Context, account, period, state string, bills int, _ time.Time) error {
	if l.recordErr != nil {
		return l.recordErr
	}
	if _, done := l.cycleRuns[account+"/"+period]; !done {
		l.cycleRuns[account+"/"+period], l.runBills[account+"/"+period] = state, bills
	}
	return nil
}

// perAccount answers the charges of each account, or its error.
type perAccount struct {
	charges map[string][]domain.RatedCharge
	fail    map[string]error
	asked   []string
}

func (p *perAccount) Charges(_ context.Context, id string) ([]domain.RatedCharge, error) {
	p.asked = append(p.asked, id)
	return p.charges[id], p.fail[id]
}

// cycleService is a service that bills each of the accounts one recurring charge, at cycleNow, as
// a replica would. Several services over the same ledger are several replicas.
func cycleService(src *perAccount, l *ledgerRepo) *Service {
	var inTx bool
	pay := &fakePayments{payments: everythingPaid()}
	l.sagas = map[string]string{"o1": "saga-1", "po-1": "saga-po"}
	s := New(l, fakeTM{inTx: &inTx}, src, pay, &fakePub{txRef: &inTx}).WithBillCycle(l, domain.DefaultCycleDay)
	s.now = func() time.Time { return cycleNow }
	return s
}

func decemberCharges(accounts ...string) *perAccount {
	p := &perAccount{charges: map[string][]domain.RatedCharge{}, fail: map[string]error{}}
	for _, a := range accounts {
		p.charges[a] = []domain.RatedCharge{charge()}
	}
	return p
}

func TestRunCycle_BillsEveryAccountOnceForTheMonthThatEnded(t *testing.T) {
	l := newLedger("c3", "c1", "c2")
	src := decemberCharges("c1", "c2", "c3")
	svc := cycleService(src, l)

	res, err := svc.RunCycle(context.Background())

	require.NoError(t, err)
	assert.Equal(t, domain.CycleResult{Period: "2026-12", Due: true, Accounts: 3, Bills: 3}, res)
	for _, a := range []string{"c1", "c2", "c3"} {
		assert.Len(t, l.bills[a+"/2026-12"], 1, a)
		assert.Equal(t, domain.RunCreated, l.cycleRuns[a+"/2026-12"], a)
		assert.Equal(t, 1, l.runBills[a+"/2026-12"], a)
	}
	assert.Equal(t, []string{"c1", "c2", "c3"}, src.asked)
}

func TestRunCycle_ASecondPassOrAnotherReplicaBillsNothingMore(t *testing.T) {
	l := newLedger("c1", "c2")
	src := decemberCharges("c1", "c2")
	_, err := cycleService(src, l).RunCycle(context.Background())
	require.NoError(t, err)
	asked := len(src.asked)

	again, err := cycleService(src, l).RunCycle(context.Background())

	require.NoError(t, err)
	assert.Equal(t, domain.CycleResult{Period: "2026-12", Due: true}, again, "every account has its cycle run: nothing is asked")
	assert.Len(t, src.asked, asked, "Rating is not read again")
	assert.Len(t, l.bills["c1/2026-12"], 1)
	assert.Len(t, l.bills["c2/2026-12"], 1)
}

// A replica that lost the race to another (it read the accounts before the other recorded them)
// runs the accounts again: RunBill finds the bills, or the charges on a bill, and makes none.
func TestRunCycle_AReplicaThatReadTheAccountsTooLateStillBillsNothingTwice(t *testing.T) {
	l := newLedger("c1")
	src := decemberCharges("c1")
	first := cycleService(src, l)
	_, err := first.RunCycle(context.Background())
	require.NoError(t, err)
	delete(l.cycleRuns, "c1/2026-12") // the other replica has not recorded its run yet

	res, err := cycleService(src, l).RunCycle(context.Background())

	require.NoError(t, err)
	assert.Equal(t, domain.CycleResult{Period: "2026-12", Due: true, Accounts: 1}, res, "an alreadyBilled run makes no bill")
	assert.Len(t, l.bills["c1/2026-12"], 1)
	assert.Equal(t, domain.RunAlreadyBilled, l.cycleRuns["c1/2026-12"])
	assert.Zero(t, l.runBills["c1/2026-12"])
}

func TestRunCycle_AFailingAccountDoesNotStopTheOthersAndIsTriedAgain(t *testing.T) {
	l := newLedger("c1", "c2", "c3")
	src := decemberCharges("c1", "c2", "c3")
	src.fail["c2"] = domain.ErrChargesUnavailable
	svc := cycleService(src, l)

	res, err := svc.RunCycle(context.Background())

	require.NoError(t, err, "a failed account is not a failed pass")
	assert.Equal(t, domain.CycleResult{Period: "2026-12", Due: true, Accounts: 3, Failed: 1, Bills: 2}, res)
	assert.Len(t, l.bills["c1/2026-12"], 1)
	assert.Empty(t, l.bills["c2/2026-12"])
	assert.Len(t, l.bills["c3/2026-12"], 1, "the account after the failing one is billed")
	assert.NotContains(t, l.cycleRuns, "c2/2026-12", "no record, so the next pass asks again")

	delete(src.fail, "c2")
	res, err = svc.RunCycle(context.Background())
	require.NoError(t, err)
	assert.Equal(t, domain.CycleResult{Period: "2026-12", Due: true, Accounts: 1, Bills: 1}, res, "only the account that failed is run")
	assert.Len(t, l.bills["c2/2026-12"], 1)
	assert.Len(t, l.bills["c1/2026-12"], 1, "and nobody is billed twice")
}

func TestRunCycle_ARunThatCouldNotBeRecordedIsCountedAndRepeatedHarmlessly(t *testing.T) {
	l := newLedger("c1")
	l.recordErr = errors.New("db down")
	svc := cycleService(decemberCharges("c1"), l)

	res, err := svc.RunCycle(context.Background())

	require.NoError(t, err)
	assert.Equal(t, domain.CycleResult{Period: "2026-12", Due: true, Accounts: 1, Failed: 1, Bills: 1}, res, "the bill was made, the record was not")
	l.recordErr = nil
	res, err = svc.RunCycle(context.Background())
	require.NoError(t, err)
	assert.Equal(t, domain.CycleResult{Period: "2026-12", Due: true, Accounts: 1}, res)
	assert.Len(t, l.bills["c1/2026-12"], 1, "the repeat made no second bill")
}

func TestRunCycle_DoesNothingBeforeTheCycleDay(t *testing.T) {
	l := newLedger("c1")
	src := decemberCharges("c1")
	svc := cycleService(src, l).WithBillCycle(l, 5)

	res, err := svc.RunCycle(context.Background())

	require.NoError(t, err)
	assert.Equal(t, domain.CycleResult{Period: "2026-12"}, res)
	assert.Empty(t, l.pages, "not even the accounts are read")
	assert.Empty(t, src.asked)

	svc.now = func() time.Time { return cycleNow.AddDate(0, 0, 3) }
	res, err = svc.RunCycle(context.Background())
	require.NoError(t, err)
	assert.Equal(t, domain.CycleResult{Period: "2026-12", Due: true, Accounts: 1, Bills: 1}, res, "on the 5th it is due")
}

func TestRunCycle_ReadsTheAccountsInPages(t *testing.T) {
	var ids []string
	for i := 0; i < cyclePage+1; i++ {
		ids = append(ids, "c"+uuid.NewString())
	}
	l := newLedger(ids...)
	src := &perAccount{charges: map[string][]domain.RatedCharge{}, fail: map[string]error{}}

	res, err := cycleService(src, l).RunCycle(context.Background())

	require.NoError(t, err)
	assert.Equal(t, cyclePage+1, res.Accounts)
	require.Len(t, l.pages, 2, "a full page is followed by another, a short one ends the pass")
	assert.Empty(t, l.pages[0][1])
	assert.Equal(t, l.pages[1][1], sortedCopy(ids)[cyclePage-1], "the next page starts after the last account of the first")
	assert.Equal(t, []int{cyclePage, cyclePage}, l.limits)
	assert.Len(t, l.cycleRuns, cyclePage+1, "an account with nothing to bill is recorded too")
	assert.Equal(t, domain.RunNothingToBill, l.cycleRuns[ids[0]+"/2026-12"])
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

func TestRunCycle_AFailureToListTheAccountsIsTheError(t *testing.T) {
	l := newLedger("c1")
	l.accountErr = errors.New("db down")

	res, err := cycleService(decemberCharges("c1"), l).RunCycle(context.Background())

	assert.EqualError(t, err, "db down")
	assert.Equal(t, domain.CycleResult{Period: "2026-12", Due: true}, res)
}

func TestRunCycle_StopsWhenItsContextEnds(t *testing.T) {
	l := newLedger("c1", "c2")
	src := decemberCharges("c1", "c2")
	ctx, cancel := context.WithCancel(context.Background())
	svc := cycleService(src, l)
	src2 := &cancelAfterFirst{perAccount: src, cancel: cancel}
	svc.src = src2

	res, err := svc.RunCycle(ctx)

	require.NoError(t, err)
	assert.Equal(t, 1, res.Accounts, "the account in progress finishes, the next is not started")
	assert.Equal(t, []string{"c1"}, src.asked)

	cancel()
	res, err = cycleService(decemberCharges("c1"), newLedger("c1")).RunCycle(ctx)
	require.NoError(t, err)
	assert.Zero(t, res.Accounts, "a context that has ended starts nothing")
}

type cancelAfterFirst struct {
	*perAccount
	cancel func()
}

func (c *cancelAfterFirst) Charges(ctx context.Context, id string) ([]domain.RatedCharge, error) {
	defer c.cancel()
	return c.perAccount.Charges(ctx, id)
}

// The first bill of an account carries the one-time fee (owner decision): the cycle bills it like
// any run does, because it is the same RunBill.
func TestRunCycle_TheOneTimeFeeGoesOnTheFirstBillOfTheCycle(t *testing.T) {
	fee := charge()
	fee.Type = domain.TypeOneTime
	fee.Date = "2026-12-10T08:00:00Z"
	l := newLedger("c1")
	src := &perAccount{charges: map[string][]domain.RatedCharge{"c1": {fee}}, fail: map[string]error{}}

	res, err := cycleService(src, l).RunCycle(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1, res.Bills)
	require.Len(t, l.bills["c1/2026-12"], 1)
	assert.Equal(t, fee.ID, l.bills["c1/2026-12"][0].Lines[0].ChargeID)
}

func TestRunCycle_AnAccountWithAChargeHeldForATransientReasonIsNotRecordedAndIsTriedAgain(t *testing.T) {
	l := newLedger("c1")
	svc := cycleService(decemberCharges("c1"), l)
	l.sagas = map[string]string{} // the order's completion event has not been consumed yet

	res, err := svc.RunCycle(context.Background())

	require.NoError(t, err)
	assert.Equal(t, domain.CycleResult{Period: "2026-12", Due: true, Accounts: 1, Deferred: 1}, res)
	assert.NotContains(t, l.cycleRuns, "c1/2026-12", "a row means done: the held charge is still to be billed")

	l.sagas = map[string]string{"o1": "saga-1", "po-1": "saga-po"} // the event arrives
	res, err = svc.RunCycle(context.Background())
	require.NoError(t, err)
	assert.Equal(t, domain.CycleResult{Period: "2026-12", Due: true, Accounts: 1, Bills: 1}, res, "the next pass bills it")
	assert.Len(t, l.bills["c1/2026-12"], 1)
	assert.Equal(t, domain.RunCreated, l.cycleRuns["c1/2026-12"])
}

func TestRunCycle_APaymentNotFoundYetAlsoDefersTheRecord(t *testing.T) {
	l := newLedger("c1")
	svc := cycleService(decemberCharges("c1"), l)
	svc.pay = &fakePayments{}

	res, err := svc.RunCycle(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1, res.Deferred)
	assert.NotContains(t, l.cycleRuns, "c1/2026-12")
}

func TestRunCycle_APermanentHoldIsStillRecorded(t *testing.T) {
	l := newLedger("c1")
	src := decemberCharges("c1")
	src.charges["c1"][0].TaxRate = ""
	svc := cycleService(src, l)

	res, err := svc.RunCycle(context.Background())

	require.NoError(t, err)
	assert.Zero(t, res.Deferred)
	assert.Contains(t, l.cycleRuns, "c1/2026-12", "a charge held for good does not keep the account in the cycle")
}

func TestHeldTransient(t *testing.T) {
	assert.True(t, domain.HeldTransient(domain.HeldOrderNotRecorded))
	assert.True(t, domain.HeldTransient(domain.HeldPaymentNotFound))
	assert.False(t, domain.HeldTransient(domain.HeldTaxRateUnknown))
	assert.False(t, domain.HeldTransient(domain.HeldProductTerminated))
}
