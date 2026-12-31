package usecase

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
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

type fakePayments struct {
	payments []domain.Payment
	err      error
	asked    string
}

func (f *fakePayments) Payments(_ context.Context, id string) ([]domain.Payment, error) {
	f.asked = id
	return f.payments, f.err
}

// everythingPaid is the payments of a customer whose checkouts all paid in full: order o1 by saga-1
// and order po-1 by saga-po, far more than the test charges ask.
func everythingPaid() []domain.Payment {
	return []domain.Payment{
		{ID: "pay-1", CorrelatorID: "saga-1", Status: domain.PaymentDone, Currency: "EUR", Amount: 1_000_000},
		{ID: "pay-po", CorrelatorID: "saga-po", Status: domain.PaymentDone, Currency: "EUR", Amount: 1_000_000},
	}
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
	// sagas is what OrderSagas returns (the two orders of the tests by default); orders keeps what
	// RecordOrder was given. allocations is what AllocatedPayments returns, allocated what
	// AllocateToBill was given, and notApplied makes it answer "already allocated".
	sagas  map[string]string
	orders [][3]string
	// afterRecord runs after RecordOrder stored an order (it lets a test make OrderSagas answer it).
	afterRecord func()
	allocations []domain.Allocation
	allocated   []domain.Allocation
	notApplied  bool
	// redirectTo makes AllocateToBill place the payment on that bill (the end of a carry chain).
	redirectTo string
	getErr     error
	// reversed keeps what ReverseAllocation was asked, reverseNone makes it answer "nothing to reverse".
	reversed    []domain.Allocation
	reverseNone bool
	// reverseAccounts is the billing account each ReverseAllocation call was scoped to.
	reverseAccounts []string
	// col is the collection side of the fake (collection_test.go).
	col fakeCollections
}

func (f *fakeRepo) ReverseAllocation(_ context.Context, account, id, status string, at time.Time) (domain.Allocation, bool, error) {
	f.reverseAccounts = append(f.reverseAccounts, account)
	a := domain.Allocation{PaymentID: id, BillID: "b1", Kind: domain.AllocBill, Amount: 500, ReversedAt: at, ReversedStatus: status}
	if f.step("reverse") != nil || f.reverseNone {
		return domain.Allocation{}, false, f.step("reverse")
	}
	f.reversed = append(f.reversed, a)
	return a, true, nil
}

func (f *fakeRepo) RecordOrder(_ context.Context, account, order, saga string) error {
	f.orders = append(f.orders, [3]string{account, order, saga})
	if f.afterRecord != nil {
		f.afterRecord()
	}
	return f.step("record-order")
}
func (f *fakeRepo) OrderSagas(context.Context, []string) (map[string]string, error) {
	return f.sagas, f.step("sagas")
}
func (f *fakeRepo) AllocatedPayments(context.Context, []string) ([]domain.Allocation, error) {
	return f.allocations, f.step("allocated")
}
func (f *fakeRepo) AllocateToBill(_ context.Context, a domain.Allocation) (domain.Allocation, bool, error) {
	f.allocated = append(f.allocated, a)
	if f.redirectTo != "" {
		a.BillID = f.redirectTo
	}
	return a, !f.notApplied, f.step("allocate")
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
func (f *fakeRepo) GetBill(context.Context, string) (domain.Bill, error) {
	if f.getErr != nil {
		return domain.Bill{}, f.getErr
	}
	return f.get, f.step("get")
}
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
	return newServiceFull(src, repo, pub, &fakePayments{payments: everythingPaid()})
}

func newServiceFull(src *fakeSource, repo *fakeRepo, pub *fakePub, pay *fakePayments) *Service {
	var inTx bool
	pub.txRef = &inTx
	if repo.sagas == nil {
		repo.sagas = map[string]string{"o1": "saga-1", "po-1": "saga-po"}
	}
	s := New(repo, fakeTM{inTx: &inTx}, src, pay, pub)
	s.now = func() time.Time { return now }
	return s
}

func charge() domain.RatedCharge {
	return domain.RatedCharge{
		ID: uuid.NewString(), Type: domain.TypeRecurring, Date: "2026-12-10T08:00:00Z", Currency: "EUR",
		Net: "10.00", Tax: "2.00", Gross: "12.00", TaxRate: "0.2", Quantity: "1", OrderID: "o1",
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

func TestRunBill_EachNewBillIsBornWithItsCollectionPending(t *testing.T) {
	repo := &fakeRepo{}

	res, err := newService(&fakeSource{charges: []domain.RatedCharge{charge()}}, repo).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	require.Len(t, res.Bills, 1)
	want := domain.NewCollection(res.Bills[0])
	assert.Equal(t, &want, res.Bills[0].Collection)
	assert.Equal(t, domain.CollectionPending, want.State)
	assert.Equal(t, res.Bills[0].BillDate, want.NextAttemptAt, "due when the bill is issued")
	assert.Equal(t, repo.created, res.Bills, "the repository stores the collection with the bill")
}

func TestRunBill_AnnouncesEachNewBillInTheTransactionOfTheBill(t *testing.T) {
	usd := charge()
	usd.Currency, usd.OrderID = "USD", "o2"
	pub := &fakePub{}
	repo := &fakeRepo{sagas: map[string]string{"o1": "saga-1", "o2": "saga-2"}}
	pay := &fakePayments{payments: append(everythingPaid(), domain.Payment{ID: "pay-2", CorrelatorID: "saga-2", Status: domain.PaymentDone, Currency: "USD", Amount: 1_000_000})}

	res, err := newServiceFull(&fakeSource{charges: []domain.RatedCharge{charge(), usd}}, repo, pub, pay).RunBill(context.Background(), "c1", "")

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

	for _, step := range []string{"lock", "period", "billed", "terminations", "unapplied", "create", "sagas", "allocated"} {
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
	assert.WithinDuration(t, time.Now(), New(nil, nil, nil, nil, nil).now(), time.Second)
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

// A run links the checkout payment of each order to the bill: what the payment paid is prepaid and
// the allocation is stored with the bill, and what earlier bills took of the payment is not paid twice.
func TestRunBill_AllocatesTheCheckoutPaymentToTheBillOfItsOrder(t *testing.T) {
	repo := &fakeRepo{allocations: []domain.Allocation{
		{PaymentID: "pay-1", Kind: domain.AllocCheckout, Amount: 200}, {PaymentID: "pay-1", Kind: domain.AllocCheckout, Amount: 100},
	}}
	pay := &fakePayments{payments: []domain.Payment{{ID: "pay-1", CorrelatorID: "saga-1", Status: domain.PaymentDone, Currency: "EUR", Amount: 1400}}}

	res, err := newServiceFull(&fakeSource{charges: []domain.RatedCharge{charge()}}, repo, &fakePub{}, pay).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	assert.Equal(t, "c1", pay.asked, "the payments are those of the customer of the billing account")
	require.Len(t, res.Bills, 1)
	b := res.Bills[0]
	assert.Equal(t, int64(1100), b.Prepaid, "the payment's remainder (1100, after the two earlier allocations) pays the line")
	require.Len(t, b.Allocations, 1)
	assert.Equal(t, domain.Allocation{PaymentID: "pay-1", BillID: b.ID, Kind: domain.AllocCheckout, OrderID: "o1", Currency: "EUR", Amount: 1100, AllocatedAt: now}, b.Allocations[0])
	assert.Equal(t, domain.StatePartiallyPaid, b.State)
	assert.Equal(t, repo.created, res.Bills, "the allocation is stored with the bill")
}

// The cents a bill wrote off because the checkout payment was a cent short of the line are in the
// result of the run that made the bill and of a re-run that finds it.
func TestRunBill_ReportsTheCentsWrittenOffAsCheckoutRounding(t *testing.T) {
	pay := &fakePayments{payments: []domain.Payment{{ID: "pay-1", CorrelatorID: "saga-1", Status: domain.PaymentDone, Currency: "EUR", Amount: 1199}}}
	repo := &fakeRepo{}

	res, err := newServiceFull(&fakeSource{charges: []domain.RatedCharge{charge()}}, repo, &fakePub{}, pay).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	require.Len(t, res.Bills, 1)
	assert.Equal(t, []domain.WriteOff{{BillID: res.Bills[0].ID, PaymentID: "pay-1", OrderID: "o1", Currency: "EUR", Amount: 1}}, res.WrittenOff)
	assert.Zero(t, res.Bills[0].AmountDue())

	again := &fakeRepo{existing: res.Bills}
	res2, err := newServiceFull(&fakeSource{charges: []domain.RatedCharge{charge()}}, again, &fakePub{}, pay).RunBill(context.Background(), "c1", "")
	require.NoError(t, err)
	assert.Equal(t, domain.RunAlreadyBilled, res2.State)
	assert.Equal(t, res.WrittenOff, res2.WrittenOff, "a re-run reports what its bills wrote off too")

	exact := &fakePayments{payments: []domain.Payment{{ID: "pay-1", CorrelatorID: "saga-1", Status: domain.PaymentDone, Currency: "EUR", Amount: 1200}}}
	res3, err := newServiceFull(&fakeSource{charges: []domain.RatedCharge{charge()}}, &fakeRepo{}, &fakePub{}, exact).RunBill(context.Background(), "c1", "")
	require.NoError(t, err)
	assert.Empty(t, res3.WrittenOff)
}

// The write-off is logged at warn once, by the run that made the bill: a re-run that finds the
// bill reports it in its answer but does not log it again.
func TestRunBill_LogsTheWriteOffOnlyWhenTheRunCreatedTheBill(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	const msg = "cents written off as checkout rounding"
	pay := &fakePayments{payments: []domain.Payment{{ID: "pay-1", CorrelatorID: "saga-1", Status: domain.PaymentDone, Currency: "EUR", Amount: 1199}}}

	res, err := newServiceFull(&fakeSource{charges: []domain.RatedCharge{charge()}}, &fakeRepo{}, &fakePub{}, pay).RunBill(context.Background(), "c1", "")
	require.NoError(t, err)
	require.Equal(t, domain.RunCreated, res.State)
	assert.Equal(t, 1, bytes.Count(buf.Bytes(), []byte(msg)), "the run that made the bill logs the write-off once")
	assert.Contains(t, buf.String(), "level=WARN")

	buf.Reset()
	again, err := newServiceFull(&fakeSource{charges: []domain.RatedCharge{charge()}}, &fakeRepo{existing: res.Bills}, &fakePub{}, pay).RunBill(context.Background(), "c1", "")
	require.NoError(t, err)
	require.Equal(t, domain.RunAlreadyBilled, again.State)
	require.NotEmpty(t, again.WrittenOff)
	assert.NotContains(t, buf.String(), msg, "a re-run does not log the write-off again")
}

// An allocation used up what the payment had, the cents it left with the payment included: a
// payment a cent over the line it paid has nothing left for the order's next bill.
func TestRunBill_TheCentsOfANegativeRoundingAreNotLeftToPrepayTheNextBill(t *testing.T) {
	repo := &fakeRepo{allocations: []domain.Allocation{{PaymentID: "pay-1", Kind: domain.AllocCheckout, Amount: 1200, Rounding: -1}}}
	pay := &fakePayments{payments: []domain.Payment{{ID: "pay-1", CorrelatorID: "saga-1", Status: domain.PaymentDone, Currency: "EUR", Amount: 1201}}}

	res, err := newServiceFull(&fakeSource{charges: []domain.RatedCharge{charge()}}, repo, &fakePub{}, pay).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	require.Len(t, res.Bills, 1)
	assert.Zero(t, res.Bills[0].Prepaid)
	assert.Equal(t, int64(1200), res.Bills[0].AmountDue())
}

func TestRunBill_AChargeOfAnOrderNotRecordedYetIsHeldNotBilledTwice(t *testing.T) {
	repo := &fakeRepo{sagas: map[string]string{}}

	res, err := newService(&fakeSource{charges: []domain.RatedCharge{charge()}}, repo).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	assert.Equal(t, domain.RunNothingToBill, res.State)
	require.Len(t, res.Held, 1)
	assert.Equal(t, domain.HeldOrderNotRecorded, res.Held[0].Reason)
	assert.Empty(t, repo.created)
}

func TestRunBill_PaymentsBeingUnavailableBillsNothing(t *testing.T) {
	repo := &fakeRepo{}
	pay := &fakePayments{err: domain.ErrPaymentsUnavailable}

	_, err := newServiceFull(&fakeSource{charges: []domain.RatedCharge{charge()}}, repo, &fakePub{}, pay).RunBill(context.Background(), "c1", "")

	assert.ErrorIs(t, err, domain.ErrPaymentsUnavailable)
	assert.Empty(t, repo.locked, "nothing is locked or written when Account Payment cannot be read")
}

func laterPayment(id, bill string, amount int64) domain.Payment {
	return domain.Payment{ID: id, CorrelatorID: "key-" + id, Status: domain.PaymentDone, Currency: "EUR", Amount: amount, BillID: bill}
}

func TestRunBill_AllocatesALaterPaymentToItsBillBeforeBilling(t *testing.T) {
	repo := &fakeRepo{get: domain.Bill{ID: "b1", BillingAccountID: "c1", Currency: "EUR"}}
	pay := &fakePayments{payments: append(everythingPaid(), laterPayment("p-late", "b1", 500))}

	_, err := newServiceFull(&fakeSource{}, repo, &fakePub{}, pay).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	require.Len(t, repo.allocated, 1)
	assert.Equal(t, domain.Allocation{PaymentID: "p-late", BillID: "b1", Kind: domain.AllocBill, Currency: "EUR", Amount: 500, AllocatedAt: now}, repo.allocated[0])
}

func TestAllocatePayments_AllocatesEachLaterPaymentOnceToTheBillItNames(t *testing.T) {
	repo := &fakeRepo{
		get: domain.Bill{ID: "b1", BillingAccountID: "c1", Currency: "EUR"},
		// p-done was allocated by an earlier call; the checkout payment of an order names no bill.
		allocations: []domain.Allocation{{PaymentID: "p-done", Kind: domain.AllocBill}, {PaymentID: "p-done", Kind: domain.AllocCheckout}},
	}
	declined := laterPayment("p-declined", "b1", 5)
	declined.Status = "declined"
	pay := &fakePayments{payments: append(everythingPaid(), laterPayment("p-done", "b1", 100), laterPayment("p-new", "b1", 700), declined)}

	res, err := newServiceFull(&fakeSource{}, repo, &fakePub{}, pay).AllocatePayments(context.Background(), "c1")

	require.NoError(t, err)
	assert.Equal(t, "c1", pay.asked)
	assert.Equal(t, []string{"c1"}, repo.locked, "under the account's lock, so it takes turns with a bill run")
	require.Len(t, res.Allocated, 1)
	assert.Equal(t, "p-new", res.Allocated[0].PaymentID)
	assert.Equal(t, int64(700), res.Allocated[0].Amount)
	assert.Equal(t, res.Allocated, repo.allocated, "a payment already allocated, and a declined one, are left alone")
	assert.Empty(t, res.Skipped)
}

func TestAllocatePayments_SkipsAPaymentWhoseBillItCannotPay(t *testing.T) {
	for name, tc := range map[string]struct {
		repo *fakeRepo
		pay  domain.Payment
		want string
	}{
		"no such bill":     {&fakeRepo{getErr: domain.ErrNotFound}, laterPayment("p", "b1", 5), domain.SkippedBillNotFound},
		"another's bill":   {&fakeRepo{get: domain.Bill{ID: "b1", BillingAccountID: "c2", Currency: "EUR"}}, laterPayment("p", "b1", 5), domain.SkippedOtherAccount},
		"another currency": {&fakeRepo{get: domain.Bill{ID: "b1", BillingAccountID: "c1", Currency: "USD"}}, laterPayment("p", "b1", 5), domain.SkippedCurrencyMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := newServiceFull(&fakeSource{}, tc.repo, &fakePub{}, &fakePayments{payments: []domain.Payment{tc.pay}}).AllocatePayments(context.Background(), "c1")

			require.NoError(t, err)
			assert.Equal(t, []domain.Skipped{{PaymentID: "p", Reason: tc.want}}, res.Skipped)
			assert.Empty(t, res.Allocated)
			assert.Empty(t, tc.repo.allocated, "it is never forced onto a bill")
		})
	}
}

// A payment that names a bill whose credit was carried on is placed by the repository on the bill that
// holds the credit now; the result says where the money went.
func TestAllocatePayments_ReportsTheBillThatHoldsTheCreditTheRepositoryPlacedThePaymentOn(t *testing.T) {
	repo := &fakeRepo{get: domain.Bill{ID: "b1", BillingAccountID: "c1", Currency: "EUR"}, redirectTo: "b3"}

	res, err := newServiceFull(&fakeSource{}, repo, &fakePub{}, &fakePayments{payments: []domain.Payment{laterPayment("p", "b1", 700)}}).AllocatePayments(context.Background(), "c1")

	require.NoError(t, err)
	require.Len(t, res.Allocated, 1)
	assert.Equal(t, "b3", res.Allocated[0].BillID)
	assert.Equal(t, "b1", repo.allocated[0].BillID, "the service asks for the bill the payment names")
}

func TestAllocatePayments_AConcurrentAllocationOfTheSamePaymentIsNotCountedTwice(t *testing.T) {
	repo := &fakeRepo{get: domain.Bill{ID: "b1", BillingAccountID: "c1", Currency: "EUR"}, notApplied: true}

	res, err := newServiceFull(&fakeSource{}, repo, &fakePub{}, &fakePayments{payments: []domain.Payment{laterPayment("p", "b1", 5)}}).AllocatePayments(context.Background(), "c1")

	require.NoError(t, err)
	assert.Empty(t, res.Allocated, "the repository said it was already allocated")
}

func TestAllocatePayments_Failures(t *testing.T) {
	ctx := context.Background()
	_, err := newService(&fakeSource{}, &fakeRepo{}).AllocatePayments(ctx, "")
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)

	repo := &fakeRepo{}
	_, err = newServiceFull(&fakeSource{}, repo, &fakePub{}, &fakePayments{err: domain.ErrPaymentsUnavailable}).AllocatePayments(ctx, "c1")
	assert.ErrorIs(t, err, domain.ErrPaymentsUnavailable)
	assert.Empty(t, repo.locked)

	pay := []domain.Payment{laterPayment("p", "b1", 5)}
	for _, step := range []string{"lock", "allocated", "get", "allocate"} {
		repo := &fakeRepo{fail: step, get: domain.Bill{ID: "b1", BillingAccountID: "c1", Currency: "EUR"}}
		_, err := newServiceFull(&fakeSource{}, repo, &fakePub{}, &fakePayments{payments: pay}).AllocatePayments(ctx, "c1")
		assert.EqualError(t, err, step+" failed", step)
	}
}

func TestOrderCompleted_RecordsTheSagaThatPaidForTheOrder(t *testing.T) {
	repo := &fakeRepo{}
	s := newService(&fakeSource{}, repo)

	require.NoError(t, s.OrderCompleted(context.Background(), domain.OrderCompletedEvent{SagaID: "saga-9", OrderID: "o9", CustomerID: "c1"}))
	assert.Equal(t, [][3]string{{"c1", "o9", "saga-9"}}, repo.orders)

	assert.ErrorIs(t, s.OrderCompleted(context.Background(), domain.OrderCompletedEvent{OrderID: "o9", CustomerID: "c1"}), domain.ErrInvalidEvent)
	repo = &fakeRepo{fail: "record-order"}
	err := newService(&fakeSource{}, repo).OrderCompleted(context.Background(), domain.OrderCompletedEvent{SagaID: "s", OrderID: "o", CustomerID: "c1"})
	assert.EqualError(t, err, "record-order failed")
}

func TestRunBill_AFailedLaterAllocationFailsTheRun(t *testing.T) {
	repo := &fakeRepo{fail: "get", get: domain.Bill{ID: "b1"}}
	pay := &fakePayments{payments: append(everythingPaid(), laterPayment("p-late", "b1", 500))}

	res, err := newServiceFull(&fakeSource{charges: []domain.RatedCharge{charge()}}, repo, &fakePub{}, pay).RunBill(context.Background(), "c1", "")

	assert.EqualError(t, err, "get failed")
	assert.Equal(t, domain.BillRunResult{}, res)
	assert.Empty(t, repo.created)
}

// The state follows what was paid, the credit carried in from an earlier bill included.
func TestRun_ACarriedCreditMovesTheStateOfTheBill(t *testing.T) {
	fee := charge()
	fee.Type = domain.TypeOneTime
	repo := &fakeRepo{balances: []domain.CreditBalance{{BillID: "final", Currency: "EUR", Amount: 500}}}

	res, err := newService(&fakeSource{charges: []domain.RatedCharge{fee}}, repo).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	require.Len(t, res.Bills, 1)
	assert.Equal(t, int64(700), res.Bills[0].AmountDue())
	assert.Equal(t, domain.StatePartiallyPaid, res.Bills[0].State, "500 of 1200 is paid by the credit")
}

func undone(id, bill, status string, amount int64) domain.Payment {
	p := laterPayment(id, bill, amount)
	p.Status = status
	return p
}

// A payment Account Payment voided or refunded after it was allocated is taken off its bill again;
// the result says which, and a payment that names no bill (a checkout one) is left alone.
func TestAllocatePayments_ReversesTheAllocationOfAVoidedOrRefundedPayment(t *testing.T) {
	repo := &fakeRepo{}
	checkout := domain.Payment{ID: "p-co", CorrelatorID: "saga-1", Status: domain.PaymentRefunded, Currency: "EUR", Amount: 10}
	pay := &fakePayments{payments: []domain.Payment{undone("p-v", "b1", domain.PaymentVoided, 500), undone("p-r", "b1", domain.PaymentRefunded, 700), checkout}}

	res, err := newServiceFull(&fakeSource{}, repo, &fakePub{}, pay).AllocatePayments(context.Background(), "c1")

	require.NoError(t, err)
	require.Len(t, res.Reversed, 2)
	assert.Equal(t, []string{"p-v", "p-r"}, []string{repo.reversed[0].PaymentID, repo.reversed[1].PaymentID})
	assert.Equal(t, []string{"c1", "c1"}, repo.reverseAccounts, "each reversal is scoped to the account whose list it came from")
	assert.Equal(t, domain.PaymentVoided, res.Reversed[0].ReversedStatus)
	assert.Equal(t, domain.PaymentRefunded, res.Reversed[1].ReversedStatus)
	assert.Equal(t, "EUR", res.Reversed[0].Currency)
	assert.Equal(t, now, res.Reversed[0].ReversedAt)
	assert.Empty(t, res.Allocated)
}

// The repository answers false for a payment that was never allocated or is reversed already: it is
// not reported, so a second call reverses nothing again.
func TestAllocatePayments_AReversalOfAnUnallocatedOrReversedPaymentIsNotReported(t *testing.T) {
	repo := &fakeRepo{reverseNone: true}
	pay := &fakePayments{payments: []domain.Payment{undone("p-v", "b1", domain.PaymentVoided, 500)}}

	res, err := newServiceFull(&fakeSource{}, repo, &fakePub{}, pay).AllocatePayments(context.Background(), "c1")

	require.NoError(t, err)
	assert.Empty(t, res.Reversed)
}

func TestAllocatePayments_AFailedReversalFailsTheCall(t *testing.T) {
	repo := &fakeRepo{fail: "reverse"}
	pay := &fakePayments{payments: []domain.Payment{undone("p-v", "b1", domain.PaymentVoided, 500)}}

	_, err := newServiceFull(&fakeSource{}, repo, &fakePub{}, pay).AllocatePayments(context.Background(), "c1")

	assert.EqualError(t, err, "reverse failed")
}

// A bill run reverses before it bills, so the bill it makes after a refund sees the money gone.
func TestRunBill_ReversesBeforeBilling(t *testing.T) {
	repo := &fakeRepo{}
	pay := &fakePayments{payments: append(everythingPaid(), undone("p-v", "b1", domain.PaymentRefunded, 500))}

	_, err := newServiceFull(&fakeSource{}, repo, &fakePub{}, pay).RunBill(context.Background(), "c1", "")

	require.NoError(t, err)
	require.Len(t, repo.reversed, 1)
}
