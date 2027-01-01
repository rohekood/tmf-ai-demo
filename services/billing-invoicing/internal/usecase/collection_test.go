package usecase

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/billing-invoicing/internal/core/domain"
)

// fakeCollections is the collection side of fakeRepo: the claimed rows it hands out and the
// updates it was given, with the same guard as the repository (an update applies only from the
// states it names).
type fakeCollections struct {
	mu       sync.Mutex
	claim    []domain.Collection
	claimErr error
	rows     map[string]*domain.Collection
	updates  []domain.CollectionUpdate
	failOn   string // a state whose update fails
	denyMove bool   // every update answers "moved on"
	claimed  struct {
		now   time.Time
		lease time.Duration
		limit int
	}
}

func (f *fakeRepo) ClaimCollections(_ context.Context, at time.Time, lease time.Duration, limit int) ([]domain.Collection, error) {
	f.col.claimed.now, f.col.claimed.lease, f.col.claimed.limit = at, lease, limit
	if f.col.rows == nil {
		f.col.rows = map[string]*domain.Collection{}
	}
	for i := range f.col.claim {
		c := f.col.claim[i]
		f.col.rows[c.BillID] = &c
	}
	return f.col.claim, f.col.claimErr
}

func (f *fakeRepo) UpdateCollection(_ context.Context, billID string, from []string, u domain.CollectionUpdate, _ time.Time) (bool, error) {
	f.col.mu.Lock()
	defer f.col.mu.Unlock()
	if f.col.failOn != "" && f.col.failOn == u.State {
		return false, errors.New("update " + u.State + " failed")
	}
	if f.col.denyMove {
		return false, nil
	}
	row := f.col.rows[billID]
	ok := false
	for _, st := range from {
		ok = ok || row.State == st
	}
	if !ok {
		return false, nil
	}
	f.col.updates = append(f.col.updates, u)
	row.State = u.State
	if u.Amount > 0 {
		row.Amount, row.Currency = u.Amount, u.Currency
	}
	if u.PaymentID != "" {
		row.PaymentID = u.PaymentID
	}
	row.FailureReason, row.LastError = u.FailureReason, u.LastError
	if !u.NextAttemptAt.IsZero() {
		row.NextAttemptAt = u.NextAttemptAt
	}
	return true, nil
}

type fakeCollector struct {
	mu      sync.Mutex
	charges []domain.CollectionCharge
	results []domain.CollectionResult
	errs    []error
}

func (f *fakeCollector) Collect(_ context.Context, c domain.CollectionCharge) (domain.CollectionResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := len(f.charges)
	f.charges = append(f.charges, c)
	var res domain.CollectionResult
	var err error
	if n < len(f.results) {
		res = f.results[n]
	}
	if n < len(f.errs) {
		err = f.errs[n]
	}
	return res, err
}

var dueBill = domain.Bill{ID: "b1", BillingAccountID: "c1", Currency: "EUR", Gross: 3630, State: domain.StateNew}

func claimed(state string, amount int64) domain.Collection {
	return domain.Collection{BillID: "b1", BillingAccountID: "c1", State: state, Amount: amount, Currency: "EUR", Attempts: 1, PaymentID: "pay-9"}
}

func collectService(t *testing.T, repo *fakeRepo, col *fakeCollector, pay *fakePayments) *Service {
	t.Helper()
	repo.get = dueBill
	s := newServiceFull(&fakeSource{}, repo, &fakePub{}, pay)
	return s.WithCollector(col)
}

func TestCollectDue_ClaimsWithTheLeaseAndBatch(t *testing.T) {
	repo := &fakeRepo{}
	s := collectService(t, repo, &fakeCollector{}, &fakePayments{})
	s.WithCollectionClaims(5*time.Minute, 3)

	n, err := s.CollectDue(context.Background())

	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, now, repo.col.claimed.now)
	assert.Equal(t, 5*time.Minute, repo.col.claimed.lease)
	assert.Equal(t, 3, repo.col.claimed.limit)

	s2 := collectService(t, &fakeRepo{}, &fakeCollector{}, &fakePayments{})
	assert.Equal(t, DefaultCollectionLease, s2.lease)
	assert.Equal(t, DefaultCollectionBatch, s2.batch)
}

func TestCollectDue_TheBackoffIsReplaceable(t *testing.T) {
	c := claimed(domain.CollectionCollecting, 3630)
	repo := &fakeRepo{col: fakeCollections{claim: []domain.Collection{c}}}
	col := &fakeCollector{errs: []error{errors.New("down")}}

	_, err := collectService(t, repo, col, &fakePayments{}).WithCollectionBackoff(func(int) time.Duration { return time.Second }).CollectDue(context.Background())

	require.NoError(t, err)
	assert.Equal(t, now.Add(time.Second), repo.col.rows["b1"].NextAttemptAt)
}

func TestCollectDue_AClaimThatFailsIsAnError(t *testing.T) {
	repo := &fakeRepo{col: fakeCollections{claimErr: errors.New("db down")}}
	n, err := collectService(t, repo, &fakeCollector{}, &fakePayments{}).CollectDue(context.Background())
	assert.ErrorContains(t, err, "db down")
	assert.Zero(t, n)
}

// The amount is read under the account's lock after the later payments are allocated, fixed on the
// row, and exactly that amount is charged; the payment is then allocated and the row collected.
func TestCollect_ChargesTheAmountDueOnceAndAllocatesIt(t *testing.T) {
	repo := &fakeRepo{col: fakeCollections{claim: []domain.Collection{claimed(domain.CollectionCollecting, 0)}}}
	col := &fakeCollector{results: []domain.CollectionResult{{Paid: true, PaymentID: "pay-9"}}}
	pay := &fakePayments{}
	s := collectService(t, repo, col, pay)

	n, err := s.CollectDue(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, []domain.CollectionCharge{{CustomerID: "c1", BillID: "b1", Currency: "EUR", Amount: 3630}}, col.charges)
	assert.Equal(t, []string{domain.CollectionCollecting, domain.CollectionCharged, domain.CollectionCollected},
		[]string{repo.col.updates[0].State, repo.col.updates[1].State, repo.col.updates[2].State})
	assert.Equal(t, int64(3630), repo.col.updates[0].Amount, "the amount is fixed before the charge")
	assert.Equal(t, "pay-9", repo.col.updates[1].PaymentID)
	assert.Equal(t, domain.CollectionCollected, repo.col.rows["b1"].State)
	assert.Contains(t, repo.locked, "c1", "the amount is read under the account's lock")
	assert.Equal(t, "c1", pay.asked, "the payments are read to allocate the new payment")
}

// A retry starts from what the books say now, not from the amount its first attempt fixed.

// retryOf is a claim of a row whose first attempt fixed 3630 and was interrupted, over a bill that
// has since changed.
func retryOf(t *testing.T, bill domain.Bill, payments ...domain.Payment) (*fakeRepo, *fakeCollector, *Service) {
	repo := &fakeRepo{col: fakeCollections{claim: []domain.Collection{claimed(domain.CollectionCollecting, 3630)}}}
	col := &fakeCollector{results: []domain.CollectionResult{{Paid: true, PaymentID: "pay-9"}}}
	s := collectService(t, repo, col, &fakePayments{payments: payments})
	repo.get = bill
	return repo, col, s
}

// storedBillPayment is the payment Account Payment keeps under the bill's key: what the first
// attempt captured, its answer lost.
func storedBillPayment(status string) domain.Payment {
	return domain.Payment{ID: "pay-9", CorrelatorID: "bill-b1", Status: status, Currency: "EUR", Amount: 3630, BillID: "b1"}
}

func TestCollect_RetryOfABillPaidInBetweenChargesNothing(t *testing.T) {
	paid := dueBill
	paid.Paid = 3630
	repo, col, s := retryOf(t, paid)

	_, err := s.CollectDue(context.Background())

	require.NoError(t, err)
	assert.Empty(t, col.charges, "a bill that owes nothing is not charged")
	assert.Equal(t, domain.CollectionNotDue, repo.col.rows["b1"].State)
}

func TestCollect_RetryOfABillCreditedInBetweenChargesWhatItOwesNow(t *testing.T) {
	credited := dueBill
	credited.Paid = 1000
	repo, col, s := retryOf(t, credited)

	_, err := s.CollectDue(context.Background())

	require.NoError(t, err)
	assert.Equal(t, []domain.CollectionCharge{{CustomerID: "c1", BillID: "b1", Currency: "EUR", Amount: 2630}}, col.charges,
		"nothing was captured under the bill's key, so the amount is re-fixed and charged")
	assert.Equal(t, int64(2630), repo.col.updates[0].Amount, "the new amount is fixed before the charge")
	assert.Equal(t, domain.CollectionCollected, repo.col.rows["b1"].State)
}

func TestCollect_RetryOfAnUnchangedBillChargesTheSameAmountWithoutRefixing(t *testing.T) {
	repo, col, s := retryOf(t, dueBill)

	_, err := s.CollectDue(context.Background())

	require.NoError(t, err)
	assert.Equal(t, int64(3630), col.charges[0].Amount)
	assert.Equal(t, domain.CollectionCharged, repo.col.updates[0].State, "no re-fix: the first update is the charge's answer")
}

func TestCollect_RetryOfABillInAnotherCurrencyIsRefixed(t *testing.T) {
	other := dueBill
	other.Currency = "USD"
	_, col, s := retryOf(t, other)

	_, err := s.CollectDue(context.Background())

	require.NoError(t, err)
	assert.Equal(t, domain.CollectionCharge{CustomerID: "c1", BillID: "b1", Currency: "USD", Amount: 3630}, col.charges[0])
}

func TestCollect_ACaptureWhoseAnswerWasLostIsSettledNeverChargedAgain(t *testing.T) {
	// The first attempt captured 3630 and its answer was lost; meanwhile a credit made the bill owe
	// less (2630). Charging 2630 would take the money twice, so the stored payment is settled.
	credited := dueBill
	credited.Paid = 1000
	for _, status := range []string{domain.PaymentDone, domain.PaymentRefunded, domain.PaymentVoided} {
		t.Run(status, func(t *testing.T) {
			repo, col, s := retryOf(t, credited, storedBillPayment(status))

			_, err := s.CollectDue(context.Background())

			require.NoError(t, err)
			assert.Empty(t, col.charges, "the gateway is not asked again")
			assert.Equal(t, domain.CollectionCharged, repo.col.updates[0].State)
			assert.Equal(t, "pay-9", repo.col.updates[0].PaymentID)
			assert.Equal(t, int64(3630), repo.col.updates[0].Amount)
			assert.Equal(t, domain.CollectionCollected, repo.col.rows["b1"].State)
		})
	}
}

func TestCollect_ACaptureWhoseAnswerWasLostIsSettledEvenWhenTheBillIsPaid(t *testing.T) {
	paid := dueBill
	paid.Paid = 3630
	repo, col, s := retryOf(t, paid, storedBillPayment(domain.PaymentDone))

	_, err := s.CollectDue(context.Background())

	require.NoError(t, err)
	assert.Empty(t, col.charges)
	assert.Equal(t, domain.CollectionCollected, repo.col.rows["b1"].State, "not notDue: the money was taken and is allocated")
}

func TestCollect_AStoredPaymentOfAnotherKeyIsNotTheBills(t *testing.T) {
	other := storedBillPayment(domain.PaymentDone)
	other.CorrelatorID = "saga-1"
	_, col, s := retryOf(t, dueBill, other)

	_, err := s.CollectDue(context.Background())

	require.NoError(t, err)
	assert.Len(t, col.charges, 1)
}

func TestCollect_ADeclineWhoseAnswerWasLostIsRecordedAndNotRetried(t *testing.T) {
	repo, col, s := retryOf(t, dueBill, storedBillPayment(domain.PaymentDeclined))

	_, err := s.CollectDue(context.Background())

	require.NoError(t, err)
	assert.Empty(t, col.charges)
	assert.Equal(t, domain.CollectionFailed, repo.col.rows["b1"].State)
	assert.Equal(t, domain.CollectDeclined, repo.col.rows["b1"].FailureReason)
}

func TestCollect_AStoredPaymentInAnUnknownStatusIsRetriedLater(t *testing.T) {
	repo, col, s := retryOf(t, dueBill, storedBillPayment("pending"))

	_, err := s.CollectDue(context.Background())

	require.NoError(t, err)
	assert.Empty(t, col.charges)
	assert.Equal(t, domain.CollectionPending, repo.col.rows["b1"].State)
	assert.Contains(t, repo.col.rows["b1"].LastError, "pending")
}

func TestCollect_AStoredPaymentThatCannotBeRecordedOrIsTakenOverIsLeftAlone(t *testing.T) {
	t.Run("update fails", func(t *testing.T) {
		repo, col, s := retryOf(t, dueBill, storedBillPayment(domain.PaymentDone))
		repo.col.failOn = domain.CollectionCharged
		_, err := s.CollectDue(context.Background())
		require.NoError(t, err)
		assert.Empty(t, col.charges)
		assert.Equal(t, domain.CollectionCollecting, repo.col.rows["b1"].State)
	})
	t.Run("taken over", func(t *testing.T) {
		repo, col, s := retryOf(t, dueBill, storedBillPayment(domain.PaymentDone))
		repo.col.denyMove = true
		_, err := s.CollectDue(context.Background())
		require.NoError(t, err)
		assert.Empty(t, col.charges)
	})
}

func TestCollect_AnAmountThatCannotBeRefixedIsNotCharged(t *testing.T) {
	credited := dueBill
	credited.Paid = 1000
	t.Run("update fails", func(t *testing.T) {
		repo, col, s := retryOf(t, credited)
		repo.col.failOn = domain.CollectionCollecting
		_, err := s.CollectDue(context.Background())
		require.NoError(t, err)
		assert.Empty(t, col.charges)
	})
	t.Run("taken over", func(t *testing.T) {
		repo, col, s := retryOf(t, credited)
		repo.col.denyMove = true
		_, err := s.CollectDue(context.Background())
		require.NoError(t, err)
		assert.Empty(t, col.charges)
	})
}

func TestCollect_PaymentsThatFailForAnotherReasonAreLoggedAndRetriedByTheLease(t *testing.T) {
	repo := &fakeRepo{col: fakeCollections{claim: []domain.Collection{claimed(domain.CollectionCollecting, 0)}}}
	col := &fakeCollector{}

	_, err := collectService(t, repo, col, &fakePayments{err: errors.New("boom")}).CollectDue(context.Background())

	require.NoError(t, err)
	assert.Empty(t, col.charges)
	assert.Equal(t, domain.CollectionCollecting, repo.col.rows["b1"].State)
}

func TestCollect_NothingDueIsRecordedAndNothingIsCharged(t *testing.T) {
	for name, bill := range map[string]domain.Bill{
		"settled":        {ID: "b1", BillingAccountID: "c1", Currency: "EUR", Gross: 1000, Prepaid: 1000},
		"credit balance": {ID: "b1", BillingAccountID: "c1", Currency: "EUR", Gross: 1000, Prepaid: 1500},
	} {
		t.Run(name, func(t *testing.T) {
			repo := &fakeRepo{col: fakeCollections{claim: []domain.Collection{claimed(domain.CollectionCollecting, 0)}}}
			col := &fakeCollector{}
			s := collectService(t, repo, col, &fakePayments{})
			repo.get = bill

			_, err := s.CollectDue(context.Background())

			require.NoError(t, err)
			assert.Empty(t, col.charges)
			assert.Equal(t, domain.CollectionNotDue, repo.col.rows["b1"].State)
		})
	}
}

func TestCollect_ADeclineIsRecordedOnTheBillAndNotRetried(t *testing.T) {
	repo := &fakeRepo{col: fakeCollections{claim: []domain.Collection{claimed(domain.CollectionCollecting, 0)}}}
	col := &fakeCollector{results: []domain.CollectionResult{{Reason: "InsufficientFunds"}}}

	_, err := collectService(t, repo, col, &fakePayments{}).CollectDue(context.Background())

	require.NoError(t, err)
	row := repo.col.rows["b1"]
	assert.Equal(t, domain.CollectionFailed, row.State)
	assert.Equal(t, "InsufficientFunds", row.FailureReason)
	assert.Len(t, col.charges, 1)
}

// The owner's rule: a bill is charged only under the customer's consent, and a bill without one is
// skipped, not failed: visible with its reason, never retried, never charged.
func TestCollect_AnUnconsentedBillIsSkippedNotFailedAndNeverRetried(t *testing.T) {
	for _, reason := range []string{domain.CollectNoConsent, domain.CollectConsentWithdrawn, domain.CollectConsentAfterBill} {
		t.Run(reason, func(t *testing.T) {
			repo := &fakeRepo{col: fakeCollections{claim: []domain.Collection{claimed(domain.CollectionCollecting, 0)}}}
			col := &fakeCollector{results: []domain.CollectionResult{{NotCharged: true, Reason: reason}}}

			_, err := collectService(t, repo, col, &fakePayments{}).CollectDue(context.Background())

			require.NoError(t, err)
			row := repo.col.rows["b1"]
			assert.Equal(t, domain.CollectionSkipped, row.State)
			assert.Equal(t, reason, row.FailureReason)
			assert.True(t, (domain.Collection{State: row.State}).Terminal(), "never claimed again")
			assert.Len(t, col.charges, 1, "Account Payment was asked once and charged nothing")
		})
	}
}

func TestCollect_TheChargeCarriesTheTimeTheBillWasIssued(t *testing.T) {
	repo := &fakeRepo{col: fakeCollections{claim: []domain.Collection{claimed(domain.CollectionCollecting, 0)}}}
	col := &fakeCollector{results: []domain.CollectionResult{{Paid: true, PaymentID: "pay-9"}}}
	s := collectService(t, repo, col, &fakePayments{})
	issued := time.Date(2026, 12, 3, 4, 5, 6, 0, time.UTC)
	repo.get.BillDate = issued

	_, err := s.CollectDue(context.Background())

	require.NoError(t, err)
	require.Len(t, col.charges, 1)
	assert.Equal(t, issued, col.charges[0].BillIssuedAt, "Account Payment checks that the consent predates it")
}

func TestCollect_ATransientFailureIsRetriedAfterABackoffAndGivesUpAtTheLimit(t *testing.T) {
	t.Run("retry", func(t *testing.T) {
		c := claimed(domain.CollectionCollecting, 3630)
		c.Attempts = 3
		repo := &fakeRepo{col: fakeCollections{claim: []domain.Collection{c}}}
		col := &fakeCollector{errs: []error{fmt.Errorf("%w: down", domain.ErrCollectionUnavailable)}}

		_, err := collectService(t, repo, col, &fakePayments{}).CollectDue(context.Background())

		require.NoError(t, err)
		row := repo.col.rows["b1"]
		assert.Equal(t, domain.CollectionPending, row.State)
		assert.Equal(t, now.Add(domain.CollectionBackoff(3)), row.NextAttemptAt)
		assert.Contains(t, row.LastError, "down")
	})
	t.Run("a very long error is cut", func(t *testing.T) {
		repo := &fakeRepo{col: fakeCollections{claim: []domain.Collection{claimed(domain.CollectionCollecting, 3630)}}}
		col := &fakeCollector{errs: []error{errors.New(string(make([]byte, 2000)))}}
		_, err := collectService(t, repo, col, &fakePayments{}).CollectDue(context.Background())
		require.NoError(t, err)
		assert.Len(t, repo.col.rows["b1"].LastError, maxLastError)
	})
	t.Run("give up", func(t *testing.T) {
		c := claimed(domain.CollectionCollecting, 3630)
		c.Attempts = domain.MaxCollectionAttempts
		repo := &fakeRepo{col: fakeCollections{claim: []domain.Collection{c}}}
		col := &fakeCollector{errs: []error{errors.New("down")}}

		_, err := collectService(t, repo, col, &fakePayments{}).CollectDue(context.Background())

		require.NoError(t, err)
		row := repo.col.rows["b1"]
		assert.Equal(t, domain.CollectionFailed, row.State)
		assert.Equal(t, domain.CollectUnavailable, row.FailureReason)
	})
}

func TestCollect_PaymentsThatCannotBeReadRetryBeforeAnyCharge(t *testing.T) {
	repo := &fakeRepo{col: fakeCollections{claim: []domain.Collection{claimed(domain.CollectionCollecting, 0)}}}
	col := &fakeCollector{}
	pay := &fakePayments{err: domain.ErrPaymentsUnavailable}

	_, err := collectService(t, repo, col, pay).CollectDue(context.Background())

	require.NoError(t, err)
	assert.Empty(t, col.charges)
	assert.Equal(t, domain.CollectionPending, repo.col.rows["b1"].State)
}

func TestCollect_AChargedRowIsOnlyAllocatedNeverChargedAgain(t *testing.T) {
	repo := &fakeRepo{col: fakeCollections{claim: []domain.Collection{claimed(domain.CollectionCharged, 3630)}}}
	col := &fakeCollector{}

	_, err := collectService(t, repo, col, &fakePayments{}).CollectDue(context.Background())

	require.NoError(t, err)
	assert.Empty(t, col.charges)
	assert.Equal(t, domain.CollectionCollected, repo.col.rows["b1"].State)
}

func TestCollect_AnAllocationThatFailsLeavesTheRowChargedForTheNextClaim(t *testing.T) {
	repo := &fakeRepo{col: fakeCollections{claim: []domain.Collection{claimed(domain.CollectionCharged, 3630)}}}
	col := &fakeCollector{}

	_, err := collectService(t, repo, col, &fakePayments{err: domain.ErrPaymentsUnavailable}).CollectDue(context.Background())

	require.NoError(t, err, "one collection's failure is logged, the pass goes on")
	assert.Equal(t, domain.CollectionCharged, repo.col.rows["b1"].State)
}

func TestCollect_AWorkerWhoseClaimWasTakenOverStopsWithoutOverwriting(t *testing.T) {
	// Charged: the state moved on (to collected by another worker) before this one recorded.
	repo := &fakeRepo{col: fakeCollections{claim: []domain.Collection{claimed(domain.CollectionCollecting, 0)}, denyMove: true}}
	col := &fakeCollector{}

	_, err := collectService(t, repo, col, &fakePayments{}).CollectDue(context.Background())

	require.NoError(t, err)
	assert.Empty(t, col.charges, "it did not charge on a claim it no longer holds")
}

func TestCollect_AnUpdateThatFailsIsLoggedAndTheNextClaimRepeatsTheStep(t *testing.T) {
	for _, state := range []string{domain.CollectionCharged, domain.CollectionFailed, domain.CollectionNotDue, domain.CollectionPending, domain.CollectionCollected, domain.CollectionCollecting} {
		t.Run(state, func(t *testing.T) {
			claim := claimed(domain.CollectionCollecting, 0)
			col := &fakeCollector{results: []domain.CollectionResult{{Paid: true, PaymentID: "pay-9"}}}
			repo := &fakeRepo{col: fakeCollections{claim: []domain.Collection{claim}, failOn: state}}
			s := collectService(t, repo, col, &fakePayments{})
			switch state {
			case domain.CollectionFailed:
				col.results = []domain.CollectionResult{{Reason: "x"}}
			case domain.CollectionNotDue:
				repo.get = domain.Bill{ID: "b1", Currency: "EUR", Gross: 10, Prepaid: 10}
			case domain.CollectionPending:
				col.results, col.errs = nil, []error{errors.New("down")}
			case domain.CollectionCollected:
				repo.col.claim = []domain.Collection{claimed(domain.CollectionCharged, 3630)}
			}
			_, err := s.CollectDue(context.Background())
			require.NoError(t, err)
		})
	}
}

func TestCollect_AStorageFailureWhileReadingTheBillIsLogged(t *testing.T) {
	later := []domain.Payment{{ID: "p", Status: domain.PaymentDone, BillID: "b1", Currency: "EUR", Amount: 5}}
	for step, payments := range map[string][]domain.Payment{"lock": nil, "get": nil, "allocated": later} {
		t.Run(step, func(t *testing.T) {
			repo := &fakeRepo{fail: step, col: fakeCollections{claim: []domain.Collection{claimed(domain.CollectionCollecting, 0)}}}
			col := &fakeCollector{}
			n, err := collectService(t, repo, col, &fakePayments{payments: payments}).CollectDue(context.Background())
			require.NoError(t, err)
			assert.Equal(t, 1, n)
			assert.Empty(t, col.charges)
		})
	}
}

func TestCollect_TwoPassesOverTheSameClaimedRowChargeOnce(t *testing.T) {
	// Two workers hold the same claim (a lease that ran out under a slow one): the row's state, not
	// the claim, decides. The second finds it past collecting and does not charge.
	repo := &fakeRepo{col: fakeCollections{claim: []domain.Collection{claimed(domain.CollectionCollecting, 0)}}}
	col := &fakeCollector{results: []domain.CollectionResult{{Paid: true, PaymentID: "pay-9"}, {Paid: true, PaymentID: "pay-9"}}}
	s := collectService(t, repo, col, &fakePayments{})

	_, err := s.CollectDue(context.Background())
	require.NoError(t, err)
	repo.col.claim = nil
	require.NoError(t, s.collect(context.Background(), claimed(domain.CollectionCollecting, 0)))

	assert.Len(t, col.charges, 1, "the stale claim's step found the row already collected")
}
