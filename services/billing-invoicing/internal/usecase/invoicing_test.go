package usecase

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/billing-invoicing/internal/core/domain"
)

var now = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

type fakeSource struct {
	charges []domain.RatedCharge
	err     error
	asked   string
}

func (f *fakeSource) Charges(_ context.Context, id string) ([]domain.RatedCharge, error) {
	f.asked = id
	return f.charges, f.err
}

// fakeRepo fails the step named in fail.
type fakeRepo struct {
	fail     string
	locked   []string
	existing []domain.Bill
	billed   map[string]bool
	created  []domain.Bill
	get      domain.Bill
	list     []domain.Bill
	// ended is what Terminations returns; recorded keeps what RecordTerminations was given.
	ended                   []domain.Termination
	recorded                []domain.Termination
	recordedFor, recordedBy string
	// the credit notes: what SaveCredits was given, what UnappliedCredits, GetCreditNote and
	// ListCreditNotes return.
	savedNotes   []domain.CreditNote
	savedSettled []domain.Termination
	unapplied    []domain.CreditNote
	creditGet    domain.CreditNote
	creditList   []domain.CreditNote
	savedCalls   int
	// balances is what OpenCreditBalances returns.
	balances []domain.CreditBalance
}

func (f *fakeRepo) OpenCreditBalances(context.Context, string, time.Time) ([]domain.CreditBalance, error) {
	return f.balances, f.step("balances")
}

func (f *fakeRepo) SaveCredits(_ context.Context, _ string, notes []domain.CreditNote, settled []domain.Termination, _ time.Time) error {
	f.savedCalls++
	f.savedNotes, f.savedSettled = notes, settled
	return f.step("save")
}
func (f *fakeRepo) UnappliedCredits(context.Context, string, time.Time) ([]domain.CreditNote, error) {
	return f.unapplied, f.step("unapplied")
}
func (f *fakeRepo) GetCreditNote(context.Context, string) (domain.CreditNote, error) {
	return f.creditGet, f.step("credit-get")
}
func (f *fakeRepo) ListCreditNotes(context.Context, string, int, int) ([]domain.CreditNote, int64, error) {
	return f.creditList, 3, f.step("credit-list")
}

func (f *fakeRepo) RecordTerminations(_ context.Context, account string, ended []domain.Termination, by string) error {
	f.recorded, f.recordedFor, f.recordedBy = ended, account, by
	return f.step("record")
}
func (f *fakeRepo) Terminations(context.Context, string) ([]domain.Termination, error) {
	return f.ended, f.step("terminations")
}

func (f *fakeRepo) step(name string) error {
	if f.fail == name {
		return errors.New(name + " failed")
	}
	return nil
}

func (f *fakeRepo) LockAccount(_ context.Context, id string) error {
	f.locked = append(f.locked, id)
	return f.step("lock")
}
func (f *fakeRepo) BillsOfPeriod(context.Context, string, string) ([]domain.Bill, error) {
	return f.existing, f.step("period")
}
func (f *fakeRepo) BilledCharges(context.Context, []string) (map[string]bool, error) {
	return f.billed, f.step("billed")
}
func (f *fakeRepo) CreateBills(_ context.Context, b []domain.Bill) error {
	f.created = append(f.created, b...)
	return f.step("create")
}
func (f *fakeRepo) GetBill(context.Context, string) (domain.Bill, error) { return f.get, f.step("get") }
func (f *fakeRepo) ListBills(context.Context, string, int, int) ([]domain.Bill, int64, error) {
	return f.list, 7, f.step("list")
}

type fakeTM struct{ inTx *bool }

func (f fakeTM) Run(ctx context.Context, fn func(context.Context) error) error {
	*f.inTx = true
	defer func() { *f.inTx = false }()
	return fn(ctx)
}

// fakePub records the bills it was asked to announce and whether each call was inside the
// transaction (the outbox row must commit with the bill); it fails with err when set.
type fakePub struct {
	bills []domain.Bill
	inTx  []bool
	err   error
	txRef *bool
}

func (f *fakePub) PublishBillIssued(_ context.Context, b domain.Bill) error {
	f.bills = append(f.bills, b)
	f.inTx = append(f.inTx, *f.txRef)
	return f.err
}

func newService(src *fakeSource, repo *fakeRepo) *Service {
	return newServiceWith(src, repo, &fakePub{})
}

func newServiceWith(src *fakeSource, repo *fakeRepo, pub *fakePub) *Service {
	var inTx bool
	pub.txRef = &inTx
	s := New(repo, fakeTM{inTx: &inTx}, src, pub)
	s.now = func() time.Time { return now }
	return s
}

func charge() domain.RatedCharge {
	return domain.RatedCharge{
		ID: uuid.NewString(), Type: domain.TypeRecurring, Date: "2026-12-10T08:00:00Z", Currency: "EUR",
		Net: "10.00", Tax: "2.00", Gross: "12.00", TaxRate: "0.2", Quantity: "1",
	}
}

func TestRunBill_CreatesTheBillOfTheUnbilledCharges(t *testing.T) {
	c := charge()
	src := &fakeSource{charges: []domain.RatedCharge{c}}
	repo := &fakeRepo{}

	res, err := newService(src, repo).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	assert.Equal(t, "c1", src.asked)
	assert.Equal(t, domain.RunCreated, res.State)
	assert.Equal(t, "2026-12", res.Period)
	require.Len(t, res.Bills, 1)
	assert.Equal(t, repo.created, res.Bills)
	assert.Equal(t, int64(1200), res.Bills[0].Gross)
	assert.Equal(t, []string{"c1"}, repo.locked, "the account is locked before anything is decided")
}

func TestRunBill_AnnouncesEachNewBillInTheTransactionOfTheBill(t *testing.T) {
	usd := charge()
	usd.Currency = "USD"
	pub := &fakePub{}

	res, err := newServiceWith(&fakeSource{charges: []domain.RatedCharge{charge(), usd}}, &fakeRepo{}, pub).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	require.Len(t, res.Bills, 2, "one bill per currency")
	assert.Equal(t, res.Bills, pub.bills, "every bill the run made is announced, once")
	assert.Equal(t, []bool{true, true}, pub.inTx, "the event is recorded on the transaction that stores the bill")
}

func TestRunBill_AFailedAnnouncementRollsTheRunBack(t *testing.T) {
	pub := &fakePub{err: errors.New("outbox down")}

	res, err := newServiceWith(&fakeSource{charges: []domain.RatedCharge{charge()}}, &fakeRepo{}, pub).RunBill(context.Background(), "c1", "")

	assert.EqualError(t, err, "outbox down", "the error rolls the transaction back: no bill without its event")
	assert.Equal(t, domain.BillRunResult{}, res)
}

func TestRunBill_AnnouncesNothingForAReRunOrAnEmptyRun(t *testing.T) {
	pub := &fakePub{}
	ctx := context.Background()

	_, err := newServiceWith(&fakeSource{charges: []domain.RatedCharge{charge()}}, &fakeRepo{existing: []domain.Bill{{ID: "b1"}}}, pub).RunBill(ctx, "c1", "2026-12")
	require.NoError(t, err)
	_, err = newServiceWith(&fakeSource{}, &fakeRepo{}, pub).RunBill(ctx, "c1", "2026-12")
	require.NoError(t, err)

	assert.Empty(t, pub.bills)
}

func TestRunBill_ReRunOfABilledPeriodReturnsTheExistingBillsAndCreatesNothing(t *testing.T) {
	existing := []domain.Bill{{ID: "b1", Period: "2026-12"}}
	repo := &fakeRepo{existing: existing}

	res, err := newService(&fakeSource{charges: []domain.RatedCharge{charge()}}, repo).RunBill(context.Background(), "c1", "2026-12")

	require.NoError(t, err)
	assert.Equal(t, domain.RunAlreadyBilled, res.State)
	assert.Equal(t, existing, res.Bills)
	assert.Empty(t, repo.created)
}

func TestRunBill_NothingToBill(t *testing.T) {
	c := charge()
	held := charge()
	held.TaxRate = ""
	repo := &fakeRepo{billed: map[string]bool{c.ID: true}}

	res, err := newService(&fakeSource{charges: []domain.RatedCharge{c, held}}, repo).RunBill(context.Background(), "c1", "2026-12")

	require.NoError(t, err)
	assert.Equal(t, domain.RunNothingToBill, res.State)
	assert.Empty(t, res.Bills)
	assert.Equal(t, []domain.HeldCharge{{ChargeID: held.ID, Reason: domain.HeldTaxRateUnknown}}, res.Held,
		"an unknown VAT rate is reported, not billed")
	assert.Empty(t, repo.created)
}

func TestRunBill_Failures(t *testing.T) {
	ok := []domain.RatedCharge{charge()}
	ctx := context.Background()

	_, err := newService(&fakeSource{}, &fakeRepo{}).RunBill(ctx, "", "")
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)
	_, err = newService(&fakeSource{}, &fakeRepo{}).RunBill(ctx, "c1", "2027-02")
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)

	src := &fakeSource{err: domain.ErrChargesUnavailable}
	repo := &fakeRepo{}
	_, err = newService(src, repo).RunBill(ctx, "c1", "")
	assert.ErrorIs(t, err, domain.ErrChargesUnavailable)
	assert.Empty(t, repo.locked, "nothing is locked or written when rating cannot be read")

	for _, step := range []string{"lock", "period", "billed", "terminations", "unapplied", "create"} {
		repo := &fakeRepo{fail: step}
		res, err := newService(&fakeSource{charges: ok}, repo).RunBill(ctx, "c1", "")
		assert.EqualError(t, err, step+" failed", step)
		assert.Equal(t, domain.BillRunResult{}, res, step)
	}
}

func TestGetBill(t *testing.T) {
	repo := &fakeRepo{get: domain.Bill{ID: "b1"}}
	s := newService(&fakeSource{}, repo)

	_, err := s.GetBill(context.Background(), "not-a-uuid")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	b, err := s.GetBill(context.Background(), uuid.NewString())
	require.NoError(t, err)
	assert.Equal(t, "b1", b.ID)
}

func TestListBills(t *testing.T) {
	repo := &fakeRepo{list: []domain.Bill{{ID: "b1"}}}
	s := newService(&fakeSource{}, repo)

	_, _, err := s.ListBills(context.Background(), "", 0, 10)
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)
	bills, total, err := s.ListBills(context.Background(), "c1", 0, 10)
	require.NoError(t, err)
	assert.Len(t, bills, 1)
	assert.Equal(t, int64(7), total)
}

func TestNew_UsesTheClock(t *testing.T) {
	assert.WithinDuration(t, time.Now(), New(nil, nil, nil, nil).now(), time.Second)
}

func TestRunBill_AProductThatEndedHasItsLaterChargesHeldBack(t *testing.T) {
	c := charge()
	c.OrderID, c.ItemID = "po-1", "i1"
	repo := &fakeRepo{ended: []domain.Termination{{OrderID: "po-1", ItemKey: "i1", At: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}}}

	res, err := newService(&fakeSource{charges: []domain.RatedCharge{c}}, repo).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	assert.Equal(t, domain.RunNothingToBill, res.State)
	assert.Equal(t, []domain.HeldCharge{{ChargeID: c.ID, Reason: domain.HeldProductTerminated}}, res.Held)
	assert.Empty(t, repo.created)
}

func terminationEvent() domain.TerminationEvent {
	return domain.TerminationEvent{
		OrderID: "term-1", CustomerID: "c1", Date: now,
		Items: []byte(`[{"id":"1","action":"delete","originalOrderId":"po-1","originalItemId":"i1"}]`),
	}
}

func TestProductsTerminated_RecordsTheEndedItemsUnderTheAccountLock(t *testing.T) {
	repo := &fakeRepo{}

	require.NoError(t, newService(&fakeSource{}, repo).ProductsTerminated(context.Background(), terminationEvent()))

	assert.Equal(t, []string{"c1"}, repo.locked)
	assert.Equal(t, "c1", repo.recordedFor)
	assert.Equal(t, "term-1", repo.recordedBy)
	assert.Equal(t, []domain.Termination{{OrderID: "po-1", ItemKey: "i1", At: now}}, repo.recorded)
}

func TestProductsTerminated_Failures(t *testing.T) {
	err := newService(&fakeSource{}, &fakeRepo{}).ProductsTerminated(context.Background(), domain.TerminationEvent{OrderID: "term-1"})
	assert.ErrorIs(t, err, domain.ErrInvalidEvent)

	for _, step := range []string{"lock", "record", "terminations", "save"} {
		repo := &fakeRepo{fail: step, ended: []domain.Termination{{OrderID: "po-1", ItemKey: "i1", At: now}}}
		err := newService(&fakeSource{charges: []domain.RatedCharge{soldCharge()}}, repo).ProductsTerminated(context.Background(), terminationEvent())
		assert.EqualError(t, err, step+" failed", step)
	}
}

// soldCharge is the first-period recurring charge of po-1/i1, rated 2026-12-10T08:00Z (31 days to
// 2027-01-10) with net 10.00, VAT 2.00 at 20%.
func soldCharge() domain.RatedCharge {
	c := charge()
	c.OrderID, c.ItemID = "po-1", "i1"
	return c
}

func pending(at time.Time) []domain.Termination {
	return []domain.Termination{{OrderID: "po-1", ItemKey: "i1", At: at, TerminationOrderID: "term-1"}}
}

func TestProductsTerminated_CreditsTheUnusedDaysInTheTransactionOfTheTermination(t *testing.T) {
	c := soldCharge()
	// ended 2026-12-20 12:00: 20 of 31 days are unused: net 10.00 x 20/31 = 6.45, VAT 1.29.
	repo := &fakeRepo{ended: pending(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))}
	src := &fakeSource{charges: []domain.RatedCharge{c}}

	require.NoError(t, newService(src, repo).ProductsTerminated(context.Background(), terminationEvent()))

	assert.Equal(t, "c1", src.asked, "the charges of the account are read from rating")
	require.Len(t, repo.savedNotes, 1)
	n := repo.savedNotes[0]
	assert.Equal(t, c.ID, n.ChargeID)
	assert.Equal(t, int64(645), n.Net)
	assert.Equal(t, int64(129), n.Tax)
	assert.Equal(t, 20, n.UnusedDays)
	assert.Equal(t, repo.ended, repo.savedSettled)
	assert.Equal(t, now, n.IssuedAt, "issued when the event is handled")
}

func TestProductsTerminated_ARedeliveryCreditsNothingAgain(t *testing.T) {
	settled := pending(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))
	settled[0].CreditSettled = true
	repo := &fakeRepo{ended: settled}

	require.NoError(t, newService(&fakeSource{charges: []domain.RatedCharge{soldCharge()}}, repo).ProductsTerminated(context.Background(), terminationEvent()))

	assert.Zero(t, repo.savedCalls, "the credit of this termination was settled by the first delivery")
}

func TestProductsTerminated_WithoutTheChargeYetTheCreditWaitsForTheNextRun(t *testing.T) {
	repo := &fakeRepo{ended: pending(now)}

	require.NoError(t, newService(&fakeSource{}, repo).ProductsTerminated(context.Background(), terminationEvent()))

	assert.Zero(t, repo.savedCalls)
	assert.Equal(t, "c1", repo.recordedFor, "the termination itself is recorded")
}

func TestProductsTerminated_RatingBeingDownDoesNotLoseTheTermination(t *testing.T) {
	repo := &fakeRepo{ended: pending(now)}

	err := newService(&fakeSource{err: domain.ErrChargesUnavailable}, repo).ProductsTerminated(context.Background(), terminationEvent())

	require.NoError(t, err, "the event is acknowledged: a retry loop that ends in the dead-letter queue would lose the hold")
	assert.Equal(t, "c1", repo.recordedFor)
	assert.Zero(t, repo.savedCalls, "the credit is settled by the next bill run")
}

func TestRunBill_SettlesTheCreditsAndAppliesThemToTheBill(t *testing.T) {
	c := soldCharge()
	repo := &fakeRepo{ended: pending(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))}
	pub := &fakePub{}

	res, err := newServiceWith(&fakeSource{charges: []domain.RatedCharge{c}}, repo, pub).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	require.Len(t, repo.savedNotes, 1, "a termination Rating booked late is settled by the run")
	require.Len(t, res.Bills, 1)
	assert.Equal(t, repo.created, res.Bills)
}

func TestRunBill_AppliesAnIssuedCreditToTheBill(t *testing.T) {
	credit := domain.CreditNote{
		ID: "cn-1", Currency: "EUR", Net: 645, Tax: 129, Gross: 774, TaxRate: "0.2000", IssuedAt: now.Add(-time.Hour), State: domain.CreditIssued,
	}
	repo := &fakeRepo{unapplied: []domain.CreditNote{credit}}
	pub := &fakePub{}

	res, err := newServiceWith(&fakeSource{}, repo, pub).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	assert.Equal(t, domain.RunCreated, res.State, "a credit alone makes the last bill, with a negative balance")
	require.Len(t, res.Bills, 1)
	b := res.Bills[0]
	require.Len(t, b.Lines, 1)
	assert.Equal(t, "cn-1", b.Lines[0].CreditNoteID)
	assert.Equal(t, int64(-774), b.AmountDue())
	assert.Equal(t, repo.created, res.Bills)
	assert.Equal(t, res.Bills, pub.bills, "the bill is announced")
}

func TestRunBill_TheCreditsWaitWhenThePeriodIsAlreadyBilled(t *testing.T) {
	credit := domain.CreditNote{ID: "cn-1", Currency: "EUR", Net: 645, Tax: 129, Gross: 774, TaxRate: "0.2000", IssuedAt: now, State: domain.CreditIssued}
	repo := &fakeRepo{existing: []domain.Bill{{ID: "b1"}}, unapplied: []domain.CreditNote{credit}}

	res, err := newService(&fakeSource{}, repo).RunBill(context.Background(), "c1", "2026-12")

	require.NoError(t, err)
	assert.Equal(t, domain.RunAlreadyBilled, res.State)
	assert.Empty(t, repo.created, "the next bill, of the next period, carries it")
}

func TestRunBill_AFailedCreditSettlementFailsTheRun(t *testing.T) {
	repo := &fakeRepo{fail: "save", ended: pending(time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC))}

	_, err := newService(&fakeSource{charges: []domain.RatedCharge{soldCharge()}}, repo).RunBill(context.Background(), "c1", "")

	assert.EqualError(t, err, "save failed")
}

func TestGetCreditNote(t *testing.T) {
	repo := &fakeRepo{creditGet: domain.CreditNote{ID: "cn-1"}}
	s := newService(&fakeSource{}, repo)

	_, err := s.GetCreditNote(context.Background(), "not-a-uuid")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	c, err := s.GetCreditNote(context.Background(), uuid.NewString())
	require.NoError(t, err)
	assert.Equal(t, "cn-1", c.ID)
}

func TestListCreditNotes(t *testing.T) {
	repo := &fakeRepo{creditList: []domain.CreditNote{{ID: "cn-1"}}}
	s := newService(&fakeSource{}, repo)

	_, _, err := s.ListCreditNotes(context.Background(), "", 0, 10)
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)
	notes, total, err := s.ListCreditNotes(context.Background(), "c1", 0, 10)
	require.NoError(t, err)
	assert.Len(t, notes, 1)
	assert.Equal(t, int64(3), total)
}

func TestRunBill_CarriesTheCreditBalanceOfAnEarlierBillToTheNextBill(t *testing.T) {
	repo := &fakeRepo{balances: []domain.CreditBalance{{BillID: "final", Currency: "EUR", Amount: 7740}}}

	res, err := newService(&fakeSource{charges: []domain.RatedCharge{soldCharge()}}, repo).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	require.Len(t, res.Bills, 1)
	b := res.Bills[0]
	assert.Equal(t, int64(7740), b.CarriedCredit)
	assert.Equal(t, []string{"final"}, b.CarriedFrom)
	assert.Equal(t, b.Gross-b.Prepaid-7740, b.AmountDue())
	assert.Equal(t, repo.created, res.Bills, "the carry is stored with the bill")
}

func TestRunBill_ACreditBalanceAloneMakesNoBill(t *testing.T) {
	repo := &fakeRepo{balances: []domain.CreditBalance{{BillID: "final", Currency: "EUR", Amount: 7740}}}

	res, err := newService(&fakeSource{}, repo).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	assert.Equal(t, domain.RunNothingToBill, res.State)
	assert.Empty(t, repo.created, "the balance stays open on its bill")
}

func TestRunBill_AFailedBalanceReadFailsTheRun(t *testing.T) {
	repo := &fakeRepo{fail: "balances"}

	_, err := newService(&fakeSource{charges: []domain.RatedCharge{soldCharge()}}, repo).RunBill(context.Background(), "c1", "")

	assert.EqualError(t, err, "balances failed")
}

func TestWithClock_TheServiceReadsTheTimeItIsGiven(t *testing.T) {
	later := time.Date(2027, 3, 15, 10, 0, 0, 0, time.UTC)
	svc := newService(&fakeSource{charges: []domain.RatedCharge{charge()}}, &fakeRepo{})

	res, err := svc.WithClock(func() time.Time { return later }).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	assert.Equal(t, "2027-03", res.Period, "the period of an empty request is the month of the clock")
}
