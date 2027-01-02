package usecase

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/customer-engagement/internal/core/domain"
)

const pricedNoVAT = `[{"unitAmount": 100, "currency": "EUR"}]`
const pricedWithVAT = `[{"itemPrice":[{"priceType":"recurring","unitPrice":100,"taxRate":0.2}],"currency":"EUR"}]`

// deadLetterOf stores the dead letter the consumer's hook would for e and err.
func deadLetterOf(t *testing.T, s *Service, e domain.OrderEvent, cause error) {
	t.Helper()
	require.NoError(t, s.RecordDeadLetter(context.Background(), e, cause))
}

func TestRecordDeadLetter_KeepsTheEventWithItsReason(t *testing.T) {
	for name, tc := range map[string]struct {
		cause  error
		reason string
	}{
		"unclassified": {fmt.Errorf("%w: x", domain.ErrUnclassifiedCustomer), domain.ReasonUnclassifiedCustomer},
		"unknown vat":  {fmt.Errorf("%w: %w", domain.ErrInvalidEvent, domain.ErrUnknownVAT), domain.ReasonUnknownVAT},
		"lookup":       {fmt.Errorf("%w: no answer", domain.ErrCustomerLookup), domain.ReasonCustomerLookupFailed},
		"invalid":      {fmt.Errorf("%w: bad items", domain.ErrInvalidEvent), domain.ReasonInvalidEvent},
		"other":        {errors.New("db down"), domain.ReasonOther},
	} {
		s, repo, _, _ := setupCustomers()
		e := event(pricedNoVAT)
		deadLetterOf(t, s, e, tc.cause)
		d := repo.deadLetters[e.OrderID]
		assert.Equal(t, tc.reason, d.Reason, name)
		assert.Equal(t, domain.DeadLetterOpen, d.State, name)
		assert.Equal(t, "cust-1", d.CustomerID, name)
		assert.Equal(t, tc.cause.Error(), d.Detail, name)
		assert.Equal(t, now, d.DeadLetteredAt, name)
		assert.JSONEq(t, pricedNoVAT, string(d.Items), name)
	}
}

func TestRecordDeadLetter_RefusesWhatCannotBeReplayedByOrderId(t *testing.T) {
	s, repo, _, _ := setupCustomers()
	ctx := context.Background()
	bad := event(pricedNoVAT)
	bad.OrderID = "nope"
	assert.ErrorIs(t, s.RecordDeadLetter(ctx, bad, errors.New("x")), domain.ErrInvalidEvent)
	noCustomer := event(pricedNoVAT)
	noCustomer.CustomerID = ""
	assert.ErrorIs(t, s.RecordDeadLetter(ctx, noCustomer, errors.New("x")), domain.ErrInvalidEvent)
	assert.Empty(t, repo.deadLetters)

	repo.saveDLErr = errors.New("db down")
	assert.EqualError(t, s.RecordDeadLetter(ctx, event(pricedNoVAT), errors.New("x")), "db down")
}

func TestListDeadLetters_FiltersAreValidated(t *testing.T) {
	s, repo, _, _ := setupCustomers()
	ctx := context.Background()
	_, _, err := s.ListDeadLetters(ctx, domain.DeadLetterOpen, domain.ReasonUnknownVAT, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, [2]string{domain.DeadLetterOpen, domain.ReasonUnknownVAT}, repo.listedDL)
	_, _, err = s.ListDeadLetters(ctx, "", "", 0, 10)
	require.NoError(t, err)
	_, _, err = s.ListDeadLetters(ctx, domain.DeadLetterAccrued, "", 0, 10)
	require.NoError(t, err)
	_, _, err = s.ListDeadLetters(ctx, "bogus", "", 0, 10)
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)
	_, _, err = s.ListDeadLetters(ctx, "", "bogus", 0, 10)
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)
}

// An order of an unknown customer, dead-lettered, replayed after Customer Management knows it.
func TestReplay_ACustomerFixedSinceIsCreditedOnItsCurrentType(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		partyType string
		items     string
		points    int64
	}{
		"B2C earns on the gross": {"Individual", pricedWithVAT, 120},
		"B2B earns on the net":   {"Organization", pricedWithVAT, 100},
	} {
		s, repo, ch, cs := setupCustomers()
		cs.err = domain.ErrNotFound
		e := event(tc.items)
		err := s.OrderCompleted(ctx, e)
		require.ErrorIs(t, err, domain.ErrUnclassifiedCustomer)
		deadLetterOf(t, s, e, err)
		assert.Empty(t, repo.accruals)

		cs.err, cs.partyType = nil, tc.partyType
		res, err := s.ReplayCompleted(ctx, e.OrderID)
		require.NoError(t, err, name)
		assert.True(t, res.Credited, name)
		assert.Equal(t, tc.points, res.Points, name)
		assert.Equal(t, tc.points, repo.balances["cust-1"], name)
		assert.Equal(t, domain.DeadLetterAccrued, res.DeadLetter.State, name)
		assert.Equal(t, 1, res.DeadLetter.Replays, name)
		assert.Equal(t, domain.DeadLetterAccrued, repo.deadLetters[e.OrderID].State, name)
		assert.Len(t, ch.sent, 1, "%s: the notification is not repeated", name)
	}
}

func TestReplay_ARepeatIsANoOpOnceAccrued(t *testing.T) {
	ctx := context.Background()
	s, repo, _, cs := setupCustomers()
	cs.err = domain.ErrNotFound
	e := event(pricedWithVAT)
	deadLetterOf(t, s, e, domain.ErrUnclassifiedCustomer)
	cs.err = nil
	_, err := s.ReplayCompleted(ctx, e.OrderID)
	require.NoError(t, err)
	asked := len(cs.asked)

	res, err := s.ReplayCompleted(ctx, e.OrderID)
	require.NoError(t, err)
	assert.False(t, res.Credited)
	assert.Equal(t, int64(120), repo.balances["cust-1"], "credited once")
	assert.Equal(t, 1, res.DeadLetter.Replays)
	assert.Len(t, cs.asked, asked, "an accrued order is not looked up again")
}

func TestReplay_AnOrderThatAccruedMeanwhileIsSettledNotCreditedTwice(t *testing.T) {
	ctx := context.Background()
	s, repo, _, cs := setupCustomers()
	e := event(pricedWithVAT)
	deadLetterOf(t, s, e, errors.New("x"))
	require.NoError(t, s.OrderCompleted(ctx, e), "re-driven by hand, it accrues")
	asked := len(cs.asked)

	res, err := s.ReplayCompleted(ctx, e.OrderID)
	require.NoError(t, err)
	assert.False(t, res.Credited)
	assert.Equal(t, domain.DeadLetterAccrued, res.DeadLetter.State)
	assert.Equal(t, int64(120), repo.balances["cust-1"])
	assert.Len(t, cs.asked, asked, "no lookup for an accrued order")
}

func TestReplay_RefusesWhatIsStillUnknownAndSaysWhy(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		partyType string
		lookupErr error
		items     string
		reason    string
	}{
		"customer still unknown":   {"", domain.ErrNotFound, pricedWithVAT, domain.ReasonUnclassifiedCustomer},
		"party type still unknown": {"Robot", nil, pricedWithVAT, domain.ReasonUnclassifiedCustomer},
		"VAT still unknown":        {"Individual", nil, pricedNoVAT, domain.ReasonUnknownVAT},
		"lookup fails again":       {"", fmt.Errorf("%w: no answer", domain.ErrCustomerLookup), pricedWithVAT, domain.ReasonCustomerLookupFailed},
		"items cannot be priced":   {"Organization", nil, `[{"unitAmount": "x"}]`, domain.ReasonInvalidEvent},
	} {
		s, repo, _, cs := setupCustomers()
		e := event(tc.items)
		deadLetterOf(t, s, e, errors.New("first failure"))
		assert.Equal(t, domain.ReasonOther, repo.deadLetters[e.OrderID].Reason)
		cs.partyType, cs.err = tc.partyType, tc.lookupErr

		res, err := s.ReplayCompleted(ctx, e.OrderID)
		var refused *domain.ReplayRefused
		require.ErrorAs(t, err, &refused, name)
		assert.Equal(t, tc.reason, refused.Reason, name)
		assert.Empty(t, repo.accruals, name)
		assert.Equal(t, domain.DeadLetterOpen, res.DeadLetter.State, name)
		stored := repo.deadLetters[e.OrderID]
		assert.Equal(t, tc.reason, stored.Reason, "%s: the dead letter shows the current reason", name)
		assert.Equal(t, domain.DeadLetterOpen, stored.State, name)
		assert.Equal(t, 1, stored.Replays, name)
		assert.Contains(t, err.Error(), tc.reason)
	}
}

func TestReplay_CanBeRefusedThenSucceed(t *testing.T) {
	ctx := context.Background()
	s, repo, _, cs := setupCustomers()
	cs.partyType = "Robot"
	e := event(pricedWithVAT)
	deadLetterOf(t, s, e, domain.ErrUnclassifiedCustomer)
	_, err := s.ReplayCompleted(ctx, e.OrderID)
	require.Error(t, err)
	cs.partyType = "Individual"
	res, err := s.ReplayCompleted(ctx, e.OrderID)
	require.NoError(t, err)
	assert.True(t, res.Credited)
	assert.Equal(t, 2, repo.deadLetters[e.OrderID].Replays)
}

func TestReplay_Failures(t *testing.T) {
	ctx := context.Background()
	s, repo, _, cs := setupCustomers()
	_, err := s.ReplayCompleted(ctx, "not-a-uuid")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = s.ReplayCompleted(ctx, event("[]").OrderID)
	assert.ErrorIs(t, err, domain.ErrNotFound, "an order with no dead letter")

	e := event(pricedWithVAT)
	deadLetterOf(t, s, e, errors.New("x"))
	repo.lockDLErr = domain.ErrReplayInProgress
	_, err = s.ReplayCompleted(ctx, e.OrderID)
	assert.ErrorIs(t, err, domain.ErrReplayInProgress)
	repo.lockDLErr = nil

	repo.hasAccrualErr = errors.New("db")
	_, err = s.ReplayCompleted(ctx, e.OrderID)
	assert.EqualError(t, err, "db")
	repo.hasAccrualErr = nil

	cs.err = errors.New("a failure that names no reason")
	_, err = s.ReplayCompleted(ctx, e.OrderID)
	assert.EqualError(t, err, "a failure that names no reason")
	assert.Equal(t, 0, repo.deadLetters[e.OrderID].Replays)
	cs.err = nil

	repo.accrueErr = errors.New("accrue failed")
	_, err = s.ReplayCompleted(ctx, e.OrderID)
	assert.EqualError(t, err, "accrue failed")
	repo.accrueErr = nil

	repo.settleErr = errors.New("settle failed")
	_, err = s.ReplayCompleted(ctx, e.OrderID)
	assert.EqualError(t, err, "settle failed")
	cs.partyType = "Robot"
	_, err = s.ReplayCompleted(ctx, e.OrderID)
	assert.EqualError(t, err, "settle failed", "a refusal that cannot be recorded fails the call")
}

// inTxTM marks whether a transaction (so the dead letter row lock) is open.
type inTxTM struct{ open bool }

func (m *inTxTM) Run(ctx context.Context, fn func(context.Context) error) error {
	m.open = true
	defer func() { m.open = false }()
	return fn(ctx)
}

// The Customer Management call (5 s) must not run while the dead letter row lock holds a pooled
// connection.
func TestReplay_TheCustomerLookupRunsBeforeTheLockNotUnderIt(t *testing.T) {
	ctx := context.Background()
	repo, cs, tm := newFakeRepo(), &fakeCustomers{partyType: "Individual"}, &inTxTM{}
	s := New(repo, tm, &fakeChannel{}, cs)
	s.now = func() time.Time { return now }
	var underLock []bool
	cs.onAsk = func() { underLock = append(underLock, tm.open) }
	e := event(pricedWithVAT)
	deadLetterOf(t, s, e, domain.ErrUnclassifiedCustomer)

	res, err := s.ReplayCompleted(ctx, e.OrderID)
	require.NoError(t, err)
	assert.True(t, res.Credited)
	assert.Equal(t, []bool{false}, underLock, "looked up once, outside the transaction")

	// A refusal of the lookup is settled inside the transaction, but still looked up outside it.
	underLock = nil
	cs.err = domain.ErrNotFound
	e2 := event(pricedWithVAT)
	deadLetterOf(t, s, e2, domain.ErrUnclassifiedCustomer)
	_, err = s.ReplayCompleted(ctx, e2.OrderID)
	require.ErrorIs(t, err, domain.ErrUnclassifiedCustomer)
	assert.Equal(t, []bool{false}, underLock)
	assert.Equal(t, 1, repo.deadLetters[e2.OrderID].Replays)
}

// The dead letter can be dead-lettered again for another customer between the read and the lock:
// the lookup done for the first customer is then void and is redone under the lock.
func TestReplay_ALookupOfAnotherCustomerIsRedoneUnderTheLock(t *testing.T) {
	ctx := context.Background()
	s, repo, _, cs := setupCustomers()
	e := event(pricedWithVAT)
	deadLetterOf(t, s, e, errors.New("x"))
	repo.afterGetDL = func() {
		d := repo.deadLetters[e.OrderID]
		d.CustomerID = "cust-2"
		repo.deadLetters[e.OrderID] = d
	}
	res, err := s.ReplayCompleted(ctx, e.OrderID)
	require.NoError(t, err)
	assert.Equal(t, []string{"cust-1", "cust-2"}, cs.asked)
	assert.Equal(t, "cust-2", res.DeadLetter.CustomerID)
	assert.Equal(t, int64(120), repo.balances["cust-2"], "credited to the customer the lock found")
	assert.Zero(t, repo.balances["cust-1"])
}

func TestReplay_AnOrderThatAccruedBetweenTheReadAndTheLockIsNotLookedUpAgain(t *testing.T) {
	ctx := context.Background()
	s, repo, _, cs := setupCustomers()
	e := event(pricedWithVAT)
	deadLetterOf(t, s, e, errors.New("x"))
	repo.afterGetDL = func() {
		d := repo.deadLetters[e.OrderID]
		d.State = domain.DeadLetterAccrued
		repo.deadLetters[e.OrderID] = d
	}
	res, err := s.ReplayCompleted(ctx, e.OrderID)
	require.NoError(t, err)
	assert.False(t, res.Credited)
	assert.Equal(t, domain.DeadLetterAccrued, res.DeadLetter.State)
	assert.Equal(t, []string{"cust-1"}, cs.asked, "the lookup was already done; the lock saw an accrued row")
	assert.Empty(t, repo.accruals)
}

func TestReplay_TheUnlockedReadFailsTheCall(t *testing.T) {
	s, repo, _, cs := setupCustomers()
	e := event(pricedWithVAT)
	deadLetterOf(t, s, e, errors.New("x"))
	repo.getDLErr = errors.New("db down")
	_, err := s.ReplayCompleted(context.Background(), e.OrderID)
	assert.EqualError(t, err, "db down")
	assert.Empty(t, cs.asked)
}

func TestReplay_TheAccrualCheckUnderTheLockFailsTheCall(t *testing.T) {
	s, repo, _, _ := setupCustomers()
	e := event(pricedWithVAT)
	deadLetterOf(t, s, e, errors.New("x"))
	repo.hasAccrualFailOn = 2 // the first check is before the lookup, the second under the lock
	_, err := s.ReplayCompleted(context.Background(), e.OrderID)
	assert.EqualError(t, err, "db down under the lock")
	assert.Equal(t, 0, repo.deadLetters[e.OrderID].Replays)
}

// An erased customer: the GDPR erasure deletes the dead letter row between the unlocked read and
// the lock. The replay is then not found, and nothing is credited or settled.
func TestReplay_ADeadLetterErasedBetweenTheReadAndTheLockIsNotFoundAndNotCredited(t *testing.T) {
	s, repo, _, _ := setupCustomers()
	e := event(pricedWithVAT)
	deadLetterOf(t, s, e, errors.New("x"))
	repo.afterGetDL = func() { delete(repo.deadLetters, e.OrderID) }
	_, err := s.ReplayCompleted(context.Background(), e.OrderID)
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Empty(t, repo.accruals)
	assert.Zero(t, repo.balances["cust-1"])
	assert.NotContains(t, repo.deadLetters, e.OrderID)
}
