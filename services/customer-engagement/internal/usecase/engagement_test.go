package usecase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/customer-engagement/internal/core/domain"
)

// fakeRepo is an in-memory repository with the idempotency of the real one: one message per
// (order, type), one accrual per order.
type fakeRepo struct {
	messages  []domain.Message
	accruals  []domain.Accrual
	balances  map[string]int64
	createErr error
	markErr   error
	accrueErr error
	getErr    error
	listErr   error
	marked    []string
	failErr   error
	lookupErr error

	// The ledger side is scripted: what Reverse / Redeem / DueLots / Expire answer, and the calls.
	reversal    domain.Reversal
	reverseErr  error
	reversed    []string
	redeemed    []string
	redeemAs    bool
	redeemErr   error
	due         [][]domain.Transaction
	dueErr      error
	expireTakes map[string]int64
	expireErr   error
	expireErrOf map[string]error // per lot, for a poison lot among good ones
	dueSkips    [][]string       // the skip list of each DueLots read
	expired     []string
	txs         []domain.Transaction

	// resend side: what LockMessageForResend answers and the calls that settle it.
	lockErr     error
	lockHook    func() // runs at each lock query (a test's way to let time pass in it)
	lockState   string // when set, the state the locked row is found in
	completeErr error
	failResErr  error
	completed   []string
	claimErr    error
	claimed     []string
	failedRes   []string

	// dead-letter side
	deadLetters   map[string]domain.DeadLetter
	saveDLErr     error
	lockDLErr     error
	getDLErr      error
	afterGetDL    func() // runs after the unlocked read, to change the row under the replay
	settleErr     error
	hasAccrualErr error
	// hasAccrualFailOn is the number of the HasAccrual call that fails (0: none).
	hasAccrualFailOn, hasAccrualCalls int
	listedDL                          [2]string
	// listedFor is the customer id each ListMessages / ListAccounts / ListTransactions was asked for.
	listedFor []string
}

// dead-letter side: the stored dead letters (by order), the scripted failures and the calls.
func (f *fakeRepo) SaveDeadLetter(_ context.Context, d domain.DeadLetter) error {
	if f.saveDLErr != nil {
		return f.saveDLErr
	}
	f.deadLetters[d.OrderID] = d
	return nil
}

func (f *fakeRepo) GetDeadLetter(_ context.Context, orderID string) (domain.DeadLetter, error) {
	if f.getDLErr != nil {
		return domain.DeadLetter{}, f.getDLErr
	}
	d, ok := f.deadLetters[orderID]
	if !ok {
		return domain.DeadLetter{}, domain.ErrNotFound
	}
	if f.afterGetDL != nil {
		f.afterGetDL()
	}
	return d, nil
}

func (f *fakeRepo) LockDeadLetter(_ context.Context, orderID string) (domain.DeadLetter, error) {
	if f.lockDLErr != nil {
		return domain.DeadLetter{}, f.lockDLErr
	}
	d, ok := f.deadLetters[orderID]
	if !ok {
		return domain.DeadLetter{}, domain.ErrNotFound
	}
	return d, nil
}

func (f *fakeRepo) SettleDeadLetter(_ context.Context, orderID, state, reason, detail string, at time.Time) error {
	if f.settleErr != nil {
		return f.settleErr
	}
	d := f.deadLetters[orderID]
	d.State, d.Reason, d.Detail, d.Replays, d.ReplayedAt = state, reason, detail, d.Replays+1, &at
	f.deadLetters[orderID] = d
	return nil
}

func (f *fakeRepo) ListDeadLetters(_ context.Context, state, reason string, _, _ int) ([]domain.DeadLetter, int64, error) {
	f.listedDL = [2]string{state, reason}
	return nil, 0, f.listErr
}

func (f *fakeRepo) HasAccrual(_ context.Context, orderID string) (bool, error) {
	f.hasAccrualCalls++
	if f.hasAccrualFailOn == f.hasAccrualCalls {
		return false, errors.New("db down under the lock")
	}
	for _, a := range f.accruals {
		if a.OrderID == orderID {
			return true, f.hasAccrualErr
		}
	}
	return false, f.hasAccrualErr
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{balances: map[string]int64{}, deadLetters: map[string]domain.DeadLetter{}}
}

func (f *fakeRepo) CreateMessage(_ context.Context, m domain.Message) (domain.Message, bool, error) {
	if f.createErr != nil {
		return domain.Message{}, false, f.createErr
	}
	for _, e := range f.messages {
		if e.OrderID == m.OrderID && e.BillID == m.BillID && e.Type == m.Type {
			return e, false, nil
		}
	}
	f.messages = append(f.messages, m)
	return m, true, nil
}

func (f *fakeRepo) MarkMessageSent(_ context.Context, id string, at, claimedAt time.Time) error {
	if f.markErr != nil {
		return f.markErr
	}
	for i := range f.messages {
		if f.messages[i].ID == id {
			if !f.holdsClaim(i, claimedAt) {
				return domain.ErrClaimLost
			}
			f.messages[i].State = domain.StateCompleted
			f.messages[i].SendTime = &at
		}
	}
	f.marked = append(f.marked, id)
	return nil
}

// holdsClaim is the repository's fence: the message's claim is still the one the sender took.
func (f *fakeRepo) holdsClaim(i int, claimedAt time.Time) bool {
	return f.messages[i].ClaimedAt != nil && f.messages[i].ClaimedAt.Equal(claimedAt)
}

func (f *fakeRepo) ClaimMessage(_ context.Context, id string, at time.Time) error {
	if f.claimErr != nil {
		return f.claimErr
	}
	for i := range f.messages {
		if f.messages[i].ID == id {
			f.messages[i].State, f.messages[i].ClaimedAt = domain.StateInProgress, &at
		}
	}
	f.claimed = append(f.claimed, id)
	return nil
}

func (f *fakeRepo) RecordSendFailure(_ context.Context, id string, claimedAt time.Time, ceiling int) (string, error) {
	if f.failErr != nil {
		return "", f.failErr
	}
	for i := range f.messages {
		if f.messages[i].ID == id {
			if !f.holdsClaim(i, claimedAt) {
				return "", domain.ErrClaimLost
			}
			f.messages[i].Attempts++
			f.messages[i].State, f.messages[i].ClaimedAt = domain.StateInitial, nil
			if f.messages[i].Attempts >= ceiling {
				f.messages[i].State = domain.StateFailed
			}
			return f.messages[i].State, nil
		}
	}
	return "", domain.ErrNotFound
}

func (f *fakeRepo) LockMessageForResend(_ context.Context, id string) (domain.Message, error) {
	if f.lockHook != nil {
		f.lockHook()
	}
	if f.lockErr != nil {
		return domain.Message{}, f.lockErr
	}
	for _, m := range f.messages {
		if m.ID == id {
			if f.lockState != "" {
				m.State = f.lockState
			}
			return m, nil
		}
	}
	return domain.Message{}, domain.ErrNotFound
}

func (f *fakeRepo) CompleteResend(_ context.Context, id string, at, claimedAt time.Time) error {
	if f.completeErr != nil {
		return f.completeErr
	}
	for i := range f.messages {
		if f.messages[i].ID == id {
			if !f.holdsClaim(i, claimedAt) {
				return domain.ErrClaimLost
			}
			f.messages[i].State, f.messages[i].Attempts, f.messages[i].SendTime = domain.StateCompleted, 0, &at
		}
	}
	f.completed = append(f.completed, id)
	return nil
}

func (f *fakeRepo) FailResend(_ context.Context, id string, claimedAt time.Time) error {
	if f.failResErr != nil {
		return f.failResErr
	}
	for i := range f.messages {
		if f.messages[i].ID == id {
			if !f.holdsClaim(i, claimedAt) {
				return domain.ErrClaimLost
			}
			f.messages[i].State, f.messages[i].Attempts = domain.StateFailed, 1
		}
	}
	f.failedRes = append(f.failedRes, id)
	return nil
}

func (f *fakeRepo) OrderCustomer(_ context.Context, orderID string) (string, error) {
	if f.lookupErr != nil {
		return "", f.lookupErr
	}
	for _, m := range f.messages {
		if m.OrderID == orderID {
			return m.CustomerID, nil
		}
	}
	return "", nil
}

func (f *fakeRepo) GetMessage(context.Context, string) (domain.Message, error) {
	return domain.Message{ID: "m"}, f.getErr
}

func (f *fakeRepo) ListMessages(_ context.Context, customerID string, _, _ int) ([]domain.Message, int64, error) {
	f.listedFor = append(f.listedFor, customerID)
	return f.messages, int64(len(f.messages)), f.listErr
}

func (f *fakeRepo) Accrue(_ context.Context, a domain.Accrual, _ string) (bool, error) {
	if f.accrueErr != nil {
		return false, f.accrueErr
	}
	for _, e := range f.accruals {
		if e.OrderID == a.OrderID {
			return false, nil
		}
	}
	f.accruals = append(f.accruals, a)
	f.balances[a.CustomerID] += a.Points
	return true, nil
}

func (f *fakeRepo) GetAccount(context.Context, string) (domain.LoyaltyAccount, error) {
	return domain.LoyaltyAccount{ID: "a"}, f.getErr
}

func (f *fakeRepo) ListAccounts(_ context.Context, customerID string) ([]domain.LoyaltyAccount, error) {
	f.listedFor = append(f.listedFor, customerID)
	return []domain.LoyaltyAccount{{ID: "a"}}, f.listErr
}

func (f *fakeRepo) Reverse(_ context.Context, orderID, _ string, _ time.Time) (domain.Reversal, error) {
	f.reversed = append(f.reversed, orderID)
	return f.reversal, f.reverseErr
}

func (f *fakeRepo) Redeem(_ context.Context, _, customerID string, points int64, reference string, _ time.Time) (bool, error) {
	f.redeemed = append(f.redeemed, fmt.Sprintf("%s/%d/%s", customerID, points, reference))
	return f.redeemAs, f.redeemErr
}

func (f *fakeRepo) DueLots(_ context.Context, _ time.Time, _ int, skip []string) ([]domain.Transaction, error) {
	f.dueSkips = append(f.dueSkips, append([]string(nil), skip...))
	if f.dueErr != nil {
		return nil, f.dueErr
	}
	if len(f.due) == 0 {
		return nil, nil
	}
	var batch []domain.Transaction
	for _, lot := range f.due[0] {
		if !slices.Contains(skip, lot.ID) {
			batch = append(batch, lot)
		}
	}
	f.due = f.due[1:]
	return batch, nil
}

func (f *fakeRepo) Expire(_ context.Context, lotID, _ string, _ time.Time) (int64, error) {
	f.expired = append(f.expired, lotID)
	if err := f.expireErrOf[lotID]; err != nil {
		return 0, err
	}
	return f.expireTakes[lotID], f.expireErr
}

func (f *fakeRepo) ListTransactions(_ context.Context, customerID string, _, _ int) ([]domain.Transaction, int64, error) {
	f.listedFor = append(f.listedFor, customerID)
	return f.txs, int64(len(f.txs)), f.listErr
}

func (f *fakeRepo) GetTransaction(context.Context, string) (domain.Transaction, error) {
	return domain.Transaction{ID: "t"}, f.getErr
}

type fakeTM struct{ err error }

func (f fakeTM) Run(ctx context.Context, fn func(context.Context) error) error {
	if f.err != nil {
		return f.err
	}
	return fn(ctx)
}

type fakeChannel struct {
	sent      []domain.Message
	err       error
	deadlines []time.Duration // the time left on each Send's context when it was called
	block     bool            // wait for the context to end, as a hung provider would
}

func (c *fakeChannel) Send(ctx context.Context, m domain.Message) error {
	if dl, ok := ctx.Deadline(); ok {
		c.deadlines = append(c.deadlines, time.Until(dl))
	} else {
		c.deadlines = append(c.deadlines, -1)
	}
	if c.block {
		<-ctx.Done()
		return ctx.Err()
	}
	if c.err != nil {
		return c.err
	}
	c.sent = append(c.sent, m)
	return nil
}

// fakeCustomers answers the customer lookup: every customer is an Individual (B2C) unless the
// test sets partyType, makes it unknown or makes the lookup fail.
type fakeCustomers struct {
	partyType string
	err       error
	asked     []string
	onAsk     func()
}

func (f *fakeCustomers) PartyType(_ context.Context, id string) (string, error) {
	f.asked = append(f.asked, id)
	if f.onAsk != nil {
		f.onAsk()
	}
	return f.partyType, f.err
}

var now = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

// setup is a service whose customer is an Organization (B2B, net): the items of these tests carry
// no taxRate, which a B2C customer's order may not.
func setup() (*Service, *fakeRepo, *fakeChannel) {
	s, repo, ch, cs := setupCustomers()
	cs.partyType = "Organization"
	return s, repo, ch
}

func setupCustomers(opts ...Option) (*Service, *fakeRepo, *fakeChannel, *fakeCustomers) {
	repo, ch, cs := newFakeRepo(), &fakeChannel{}, &fakeCustomers{partyType: "Individual"}
	s := New(repo, fakeTM{}, ch, cs, opts...)
	s.now = func() time.Time { return now }
	return s, repo, ch, cs
}

func event(items string) domain.OrderEvent {
	return domain.OrderEvent{OrderID: uuid.NewString(), CustomerID: "cust-1", Items: json.RawMessage(items)}
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestOrderCreated_SendsOneNotificationPerOrder(t *testing.T) {
	s, repo, ch := setup()
	e := event("")

	require.NoError(t, s.OrderCreated(context.Background(), e))
	require.NoError(t, s.OrderCreated(context.Background(), e), "a redelivery")

	require.Len(t, ch.sent, 1, "sent once")
	assert.Equal(t, domain.TypeOrderCreated, ch.sent[0].Type)
	assert.Equal(t, "cust-1", ch.sent[0].CustomerID)
	require.Len(t, repo.messages, 1)
	assert.Equal(t, domain.StateCompleted, repo.messages[0].State)
	assert.Equal(t, now, *repo.messages[0].SendTime)
}

func TestOrderCreated_ResendsAMessageTheChannelFailedOn(t *testing.T) {
	s, repo, ch := setup()
	e := event("")
	ch.err = errors.New("channel down")

	require.Error(t, s.OrderCreated(context.Background(), e))
	require.Len(t, repo.messages, 1)
	assert.Equal(t, domain.StateInitial, repo.messages[0].State, "stored, not sent")

	ch.err = nil
	require.NoError(t, s.OrderCreated(context.Background(), e), "the redelivery sends it")
	require.Len(t, ch.sent, 1)
	assert.Equal(t, domain.StateCompleted, repo.messages[0].State)
	assert.Len(t, repo.messages, 1, "still one message")
}

func TestOrderCreated_FailuresAreReturnedForRedelivery(t *testing.T) {
	t.Run("insert", func(t *testing.T) {
		s, repo, _ := setup()
		repo.createErr = errors.New("db")
		assert.EqualError(t, s.OrderCreated(context.Background(), event("")), "db")
	})
	t.Run("transaction", func(t *testing.T) {
		s, _, _ := setup()
		s.tm = fakeTM{err: errors.New("tx")}
		assert.EqualError(t, s.OrderCreated(context.Background(), event("")), "tx")
	})
	t.Run("marking it sent", func(t *testing.T) {
		s, repo, ch := setup()
		repo.markErr = errors.New("mark")
		assert.EqualError(t, s.OrderCreated(context.Background(), event("")), "mark")
		assert.Len(t, ch.sent, 1)
	})
}

func TestOrderEvents_AreTriagedBeforeAnythingIsWritten(t *testing.T) {
	s, repo, ch := setup()
	logs := captureLog(t)

	bad := domain.OrderEvent{OrderID: "nope", CustomerID: "c"}
	assert.ErrorIs(t, s.OrderCreated(context.Background(), bad), domain.ErrInvalidEvent)
	assert.ErrorIs(t, s.OrderCompleted(context.Background(), bad), domain.ErrInvalidEvent)

	noCustomer := domain.OrderEvent{OrderID: uuid.NewString()}
	assert.NoError(t, s.OrderCreated(context.Background(), noCustomer))
	assert.NoError(t, s.OrderCompleted(context.Background(), noCustomer))

	assert.Empty(t, repo.messages)
	assert.Empty(t, repo.accruals)
	assert.Empty(t, ch.sent)
	assert.Contains(t, logs.String(), "order created event without a customerId")
	assert.Contains(t, logs.String(), "order completed event without a customerId")
}

func TestOrderCompleted_AccruesPointsAndNotifiesOncePerOrder(t *testing.T) {
	s, repo, ch := setup()
	logs := captureLog(t)
	e := event(`[{"unitAmount": 49.99, "quantity": 2, "currency": "EUR"}]`)

	require.NoError(t, s.OrderCompleted(context.Background(), e))
	require.NoError(t, s.OrderCompleted(context.Background(), e), "a redelivery")
	require.NoError(t, s.OrderCompleted(context.Background(), e), "and another")

	require.Len(t, repo.accruals, 1)
	assert.Equal(t, int64(99), repo.accruals[0].Points)
	assert.Equal(t, "99.98", repo.accruals[0].Basis)
	assert.Equal(t, "EUR", repo.accruals[0].Currency)
	assert.Equal(t, now, repo.accruals[0].CreatedAt)
	assert.Equal(t, int64(99), repo.balances["cust-1"], "credited once")
	require.Len(t, ch.sent, 1)
	assert.Equal(t, domain.TypeOrderCompleted, ch.sent[0].Type)
	assert.Contains(t, logs.String(), "loyalty points accrued")
	assert.Contains(t, logs.String(), "already accrued")
}

func TestOrderCompleted_ADifferentOrderAccruesAgain(t *testing.T) {
	s, repo, _ := setup()
	require.NoError(t, s.OrderCompleted(context.Background(), event(`[{"unitAmount": 10}]`)))
	require.NoError(t, s.OrderCompleted(context.Background(), event(`[{"unitAmount": 5}]`)))
	assert.Equal(t, int64(15), repo.balances["cust-1"])
}

func TestOrderCompleted_FailuresAreReturnedForRedelivery(t *testing.T) {
	t.Run("unusable items", func(t *testing.T) {
		s, repo, _ := setup()
		err := s.OrderCompleted(context.Background(), event(`{"x":1}`))
		assert.ErrorIs(t, err, domain.ErrInvalidEvent)
		assert.Empty(t, repo.accruals)
	})
	t.Run("accrual", func(t *testing.T) {
		s, _, ch := setup()
		s.repo.(*fakeRepo).accrueErr = errors.New("db")
		assert.EqualError(t, s.OrderCompleted(context.Background(), event(`[]`)), "db")
		assert.Len(t, ch.sent, 1, "the customer is told the order is completed whatever the points do")
	})
	t.Run("points after the notification", func(t *testing.T) {
		s, repo, ch := setup()
		ch.err = errors.New("channel down")
		e := event(`[{"unitAmount": 10}]`)
		require.Error(t, s.OrderCompleted(context.Background(), e))
		assert.Empty(t, repo.accruals, "no points before the notification has been settled")
		ch.err = nil
		require.NoError(t, s.OrderCompleted(context.Background(), e))
		assert.Equal(t, int64(10), repo.balances["cust-1"])
		require.NoError(t, s.OrderCompleted(context.Background(), e))
		assert.Equal(t, int64(10), repo.balances["cust-1"], "a redelivery does not credit again")
		assert.Len(t, ch.sent, 1)
	})
}

func TestReads(t *testing.T) {
	s, repo, _ := setup()
	ctx := context.Background()
	id := uuid.NewString()

	m, err := s.GetMessage(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "m", m.ID)
	_, err = s.GetMessage(ctx, "not-a-uuid")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	a, err := s.GetAccount(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "a", a.ID)
	_, err = s.GetAccount(ctx, "not-a-uuid")
	assert.ErrorIs(t, err, domain.ErrNotFound)

	_, total, err := s.ListMessages(ctx, "cust-1", 0, 10)
	require.NoError(t, err)
	assert.Zero(t, total)
	_, _, err = s.ListMessages(ctx, "", 0, 10)
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)

	accounts, err := s.ListAccounts(ctx, "cust-1")
	require.NoError(t, err)
	assert.Len(t, accounts, 1)
	_, err = s.ListAccounts(ctx, "")
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)

	repo.getErr = errors.New("db")
	_, err = s.GetMessage(ctx, id)
	assert.EqualError(t, err, "db")
}

// A message the channel keeps refusing is retried (the error is returned, so the event is retried
// and redelivered) until the ceiling, then it is failed, the event is acknowledged and no later
// delivery sends it.
func TestNotify_ABrokenChannelFailsTheMessageAtTheCeiling(t *testing.T) {
	s, repo, ch := setup()
	logs := captureLog(t)
	e := event("")
	ch.err = errors.New("channel down for jane@example.com")

	for i := 1; i < domain.MaxSendAttempts; i++ {
		require.Error(t, s.OrderCreated(context.Background(), e), "attempt %d is retried", i)
		assert.Equal(t, domain.StateInitial, repo.messages[0].State)
		assert.Equal(t, i, repo.messages[0].Attempts)
	}
	require.NoError(t, s.OrderCreated(context.Background(), e), "the last attempt gives up and acknowledges")
	assert.Equal(t, domain.StateFailed, repo.messages[0].State)
	assert.Equal(t, domain.MaxSendAttempts, repo.messages[0].Attempts)
	assert.Contains(t, logs.String(), "left for an operator")
	assert.NotContains(t, logs.String(), "jane@example.com", "the channel's cause may hold the contact: not logged here")

	ch.err = nil
	require.NoError(t, s.OrderCreated(context.Background(), e), "a redelivery")
	assert.Empty(t, ch.sent, "a failed message is not sent by an event")
	assert.Equal(t, domain.StateFailed, repo.messages[0].State)
}

func TestNotify_CountingAFailureCanItselfFail(t *testing.T) {
	s, repo, ch := setup()
	ch.err = errors.New("channel down")
	repo.failErr = errors.New("db")
	assert.EqualError(t, s.OrderCreated(context.Background(), event("")), "db")
}

func TestOrderHeld_NotifiesOncePerOrder(t *testing.T) {
	s, repo, ch := setup()
	e := event("")
	require.NoError(t, s.OrderHeld(context.Background(), e))
	require.NoError(t, s.OrderHeld(context.Background(), e))
	require.Len(t, ch.sent, 1)
	assert.Equal(t, domain.TypeOrderHeld, ch.sent[0].Type)
	assert.Equal(t, "cust-1", repo.messages[0].CustomerID)
}

func TestCustomerIsResolvedFromTheOrdersEarlierMessage(t *testing.T) {
	ctx := context.Background()
	t.Run("cancelled", func(t *testing.T) {
		s, _, ch := setup()
		e := event("")
		require.NoError(t, s.OrderCreated(ctx, e))
		bare := domain.OrderEvent{OrderID: e.OrderID, Result: domain.ResultCancelled}
		require.NoError(t, s.OrderCancelled(ctx, bare))
		require.NoError(t, s.OrderCancelled(ctx, bare), "a redelivery")
		require.Len(t, ch.sent, 2)
		assert.Equal(t, domain.TypeOrderCancelled, ch.sent[1].Type)
		assert.Equal(t, "cust-1", ch.sent[1].CustomerID)
	})
	t.Run("rejected after held", func(t *testing.T) {
		s, _, ch := setup()
		e := event("")
		require.NoError(t, s.OrderHeld(ctx, e))
		for _, result := range []string{domain.ResultApplied, domain.ResultAlreadyApplied} {
			require.NoError(t, s.OrderReviewed(ctx, domain.OrderEvent{OrderID: e.OrderID, Decision: domain.DecisionRejected, Result: result}))
		}
		require.Len(t, ch.sent, 2, "held, then one rejection however often it is reported")
		assert.Equal(t, domain.TypeOrderRejected, ch.sent[1].Type)
	})
	t.Run("an event's own customerId is not looked up", func(t *testing.T) {
		s, repo, ch := setup()
		repo.lookupErr = errors.New("not called")
		e := event("")
		require.NoError(t, s.OrderCancelled(ctx, domain.OrderEvent{OrderID: e.OrderID, CustomerID: "c-9", Result: domain.ResultCancelled}))
		assert.Equal(t, "c-9", ch.sent[0].CustomerID)
	})
}

func TestOrderOutcomes_ThatChangeNothingForTheCustomerSendNothing(t *testing.T) {
	s, repo, ch := setup()
	ctx := context.Background()
	id := uuid.NewString()
	for _, r := range []string{"already_cancelled", "not_found", ""} {
		require.NoError(t, s.OrderCancelled(ctx, domain.OrderEvent{OrderID: id, CustomerID: "c", Result: r}))
	}
	for _, e := range []domain.OrderEvent{
		{Decision: "approved", Result: "applied"}, {Decision: "approved", Result: "already_applied"},
		{Decision: "rejected", Result: "conflict"}, {Decision: "rejected"}, {},
	} {
		e.OrderID, e.CustomerID = id, "c"
		require.NoError(t, s.OrderReviewed(ctx, e))
	}
	assert.Empty(t, repo.messages)
	assert.Empty(t, ch.sent)
}

func TestHeldCancelledAndReviewedAreTriaged(t *testing.T) {
	ctx := context.Background()
	logs := captureLog(t)
	s, repo, ch := setup()
	unknown := domain.OrderEvent{OrderID: uuid.NewString()}

	held := unknown
	assert.NoError(t, s.OrderHeld(ctx, held))
	cancelled := unknown
	cancelled.Result = domain.ResultCancelled
	assert.NoError(t, s.OrderCancelled(ctx, cancelled))
	rejected := unknown
	rejected.Decision, rejected.Result = domain.DecisionRejected, domain.ResultApplied
	assert.NoError(t, s.OrderReviewed(ctx, rejected))
	assert.Empty(t, repo.messages)
	assert.Empty(t, ch.sent)
	for _, what := range []string{"order held", "order cancelled", "order rejected"} {
		assert.Contains(t, logs.String(), what+" event without a customerId")
	}

	bad := domain.OrderEvent{OrderID: "nope", Result: domain.ResultCancelled}
	assert.ErrorIs(t, s.OrderHeld(ctx, bad), domain.ErrInvalidEvent)
	assert.ErrorIs(t, s.OrderCancelled(ctx, bad), domain.ErrInvalidEvent)
	bad.Decision, bad.Result = domain.DecisionRejected, domain.ResultApplied
	assert.ErrorIs(t, s.OrderReviewed(ctx, bad), domain.ErrInvalidEvent)

	repo.lookupErr = errors.New("db")
	assert.EqualError(t, s.OrderHeld(ctx, unknown), "db", "a failed lookup is retried, not dropped")
}

// Since gap-025-order-management-customer-id-on-order-events the held, reviewed and cancelled events
// carry the customerId, so an order is only dropped when the event has none and no message of the
// order is stored (an event published before that change, or an order without a customer). The
// event is acknowledged and nothing is written or sent; if this fails, the consumer started to
// notify such orders and this test (and the triage doc) must change with it.
func TestHeldAndRejectedWithoutAnyCustomerAreAckedAndWriteNothing(t *testing.T) {
	ctx := context.Background()
	s, repo, ch := setup()
	orderID := uuid.NewString()

	assert.NoError(t, s.OrderHeld(ctx, domain.OrderEvent{OrderID: orderID}))
	assert.NoError(t, s.OrderReviewed(ctx, domain.OrderEvent{OrderID: orderID, Decision: domain.DecisionRejected, Result: domain.ResultApplied}))

	assert.Empty(t, repo.messages, "no message is stored")
	assert.Empty(t, ch.sent, "nothing is sent")
	assert.Empty(t, repo.accruals)
}

// The deliver path claims the row (the lock Resend takes) before it sends: a row held by a resend
// is not sent a second time; the event is retried, and by then finds it settled.
func TestDeliver_ARowAnotherTransactionHoldsIsNotSentAndTheEventIsRetried(t *testing.T) {
	s, repo, ch := setup()
	clock := now
	s.now = func() time.Time { return clock }
	s.sleep = func(_ context.Context, d time.Duration) error {
		if d <= 0 { // the deadline check let a spent bound through: fail now instead of spinning
			t.Fatalf("asked to pause %v at %v into the bound", d, clock.Sub(now))
		}
		clock = clock.Add(d)
		return nil
	}
	repo.lockErr = domain.ErrResendInProgress

	err := s.OrderCreated(context.Background(), event(""))

	assert.ErrorIs(t, err, domain.ErrResendInProgress)
	assert.Empty(t, ch.sent)

	repo.lockErr = nil
	repo.messages[0].State = domain.StateCompleted // the holder committed
	require.NoError(t, s.OrderCreated(context.Background(), domain.OrderEvent{OrderID: repo.messages[0].OrderID, CustomerID: "cust-1"}))
	assert.Empty(t, ch.sent, "the retry finds it completed")
}

func TestDeliver_AMessageSettledBetweenTheInsertAndTheClaimIsNotSent(t *testing.T) {
	s, repo, ch := setup()
	repo.lockState = domain.StateCompleted // the row, once locked, is no longer initial

	require.NoError(t, s.OrderCreated(context.Background(), event("")))
	assert.Empty(t, ch.sent)
	assert.Empty(t, repo.marked)
}

func TestDeliver_ClaimFailuresAreReturned(t *testing.T) {
	s, repo, ch := setup()
	repo.lockErr = errors.New("db")
	assert.EqualError(t, s.OrderCreated(context.Background(), event("")), "db")
	assert.Empty(t, ch.sent)
}

// Both sends happen inside an open row-lock transaction, so each is bounded by a deadline shorter
// than any statement or idle-in-transaction timeout; a provider that hangs is a refusal.
func TestChannelSend_IsBoundedByADeadline(t *testing.T) {
	ctx := context.Background()
	t.Run("deliver", func(t *testing.T) {
		s, _, ch := setup()
		require.NoError(t, s.OrderCreated(ctx, event("")))
		require.Len(t, ch.deadlines, 1)
		assert.Greater(t, ch.deadlines[0], time.Duration(0))
		assert.LessOrEqual(t, ch.deadlines[0], DefaultSendTimeout)
	})
	t.Run("resend", func(t *testing.T) {
		s, repo, ch := setup()
		m := stored(repo, domain.StateFailed, 3)
		_, err := s.Resend(ctx, m.ID)
		require.NoError(t, err)
		require.Len(t, ch.deadlines, 1)
		assert.Greater(t, ch.deadlines[0], time.Duration(0))
		assert.LessOrEqual(t, ch.deadlines[0], DefaultSendTimeout)
	})
	t.Run("a hung provider is a refusal on deliver", func(t *testing.T) {
		s, repo, ch := setup()
		s.sendTimeout = 20 * time.Millisecond
		ch.block = true
		err := s.OrderCreated(ctx, event(""))
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, 1, repo.messages[0].Attempts, "counted")
	})
	t.Run("a hung provider is a refusal on resend", func(t *testing.T) {
		s, repo, ch := setup()
		s.sendTimeout = 20 * time.Millisecond
		ch.block = true
		m := stored(repo, domain.StateFailed, 3)
		_, err := s.Resend(ctx, m.ID)
		assert.ErrorIs(t, err, domain.ErrSendFailed)
		assert.Equal(t, domain.StateFailed, repo.messages[0].State)
	})
	t.Run("the default is shorter than the consumer's 30s message timeout", func(t *testing.T) {
		assert.Less(t, DefaultSendTimeout, ConsumerMessageTimeout)
		s, _, _ := setup()
		assert.Equal(t, DefaultSendTimeout, s.sendTimeout)
		WithSendTimeout(time.Second)(s)
		assert.Equal(t, time.Second, s.sendTimeout)
	})
}

func TestOrderCompleted_UsesTheConfiguredRules(t *testing.T) {
	s, repo, _, _ := setupCustomers(WithRules(domain.Rules{ExpiryDays: 30}))
	items := `[{"quantity": 1, "currency": "EUR", "itemPrice": [{"priceType": "recurring", "unitPrice": 100, "taxRate": 0.25}]}]`

	require.NoError(t, s.OrderCompleted(context.Background(), event(items)))

	require.Len(t, repo.accruals, 1)
	assert.Equal(t, int64(125), repo.accruals[0].Points, "an Individual (B2C) earns on the gross amount")
	assert.Equal(t, "125.00", repo.accruals[0].Basis)
	assert.Equal(t, domain.CustomerB2C, repo.accruals[0].CustomerType)
	require.NotNil(t, repo.accruals[0].ExpiresAt)
	assert.Equal(t, now.AddDate(0, 0, 30), *repo.accruals[0].ExpiresAt)

	s2, repo2, _ := setup()
	require.NoError(t, s2.OrderCompleted(context.Background(), event(items)))
	assert.Nil(t, repo2.accruals[0].ExpiresAt, "the default: points never expire")
}

func TestOrderCompleted_TheBasisFollowsTheCustomerType(t *testing.T) {
	items := `[{"quantity": 2, "currency": "EUR", "itemPrice": [{"priceType": "recurring", "unitPrice": 50, "taxRate": 0.25},
		{"priceType": "oneTime", "unitPrice": 30}]}]`
	for name, tc := range map[string]struct {
		partyType, customerType, basis string
		points                         int64
	}{
		"individual":        {"Individual", domain.CustomerB2C, "125.00", 125},
		"spelling is loose": {" individual ", domain.CustomerB2C, "125.00", 125},
		"organization":      {"Organization", domain.CustomerB2B, "100.00", 100},
		"upper case":        {"ORGANIZATION", domain.CustomerB2B, "100.00", 100},
	} {
		s, repo, ch, cs := setupCustomers()
		cs.partyType = tc.partyType
		require.NoError(t, s.OrderCompleted(context.Background(), event(items)), name)
		require.Len(t, repo.accruals, 1, name)
		assert.Equal(t, tc.points, repo.accruals[0].Points, name)
		assert.Equal(t, tc.basis, repo.accruals[0].Basis, name)
		assert.Equal(t, tc.customerType, repo.accruals[0].CustomerType, name)
		assert.Equal(t, []string{"cust-1"}, cs.asked, name)
		assert.Len(t, ch.sent, 1, name)
	}
}

func TestOrderCompleted_ACustomerOfUnknownTypeEarnsNothingAndIsDeadLettered(t *testing.T) {
	logs := captureLog(t)
	for name, tc := range map[string]struct {
		partyType string
		err       error
	}{
		"no party type":      {"", nil},
		"another party type": {"Robot", nil},
		"unknown customer":   {"", domain.ErrNotFound},
	} {
		s, repo, ch, cs := setupCustomers()
		cs.partyType, cs.err = tc.partyType, tc.err
		err := s.OrderCompleted(context.Background(), event(`[{"unitAmount": 10}]`))
		assert.ErrorIs(t, err, domain.ErrUnclassifiedCustomer, name)
		assert.Empty(t, repo.accruals, "%s: never guessed at", name)
		assert.Len(t, ch.sent, 1, "%s: the customer is still notified", name)
	}
	assert.NotContains(t, logs.String(), "loyalty points accrued")
}

func TestOrderCompleted_AFailedCustomerLookupIsRetried(t *testing.T) {
	s, repo, ch, cs := setupCustomers()
	cs.partyType = "Organization"
	cs.err = errors.New("no answer")
	e := event(`[{"unitAmount": 10}]`)
	err := s.OrderCompleted(context.Background(), e)
	assert.EqualError(t, err, "no answer")
	assert.NotErrorIs(t, err, domain.ErrUnclassifiedCustomer, "a dependency failure is not a verdict on the customer")
	assert.Empty(t, repo.accruals)

	cs.err = nil
	require.NoError(t, s.OrderCompleted(context.Background(), e), "the redelivery accrues")
	assert.Equal(t, int64(10), repo.balances["cust-1"])
	assert.Len(t, ch.sent, 1, "the notification went out once")
}

func TestOrderCancelled_ReversesThePointsOfTheOrder(t *testing.T) {
	ctx := context.Background()
	s, repo, ch := setup()
	logs := captureLog(t)
	id := uuid.NewString()

	repo.reversal = domain.Reversal{Found: true, Applied: true, Points: 99}
	require.NoError(t, s.OrderCancelled(ctx, domain.OrderEvent{OrderID: id, CustomerID: "c", Result: domain.ResultCancelled}))
	assert.Equal(t, []string{id}, repo.reversed)
	assert.Contains(t, logs.String(), "loyalty points reversed")
	require.Len(t, ch.sent, 1, "and the customer is still notified")

	repo.reversal = domain.Reversal{Found: true}
	require.NoError(t, s.OrderCancelled(ctx, domain.OrderEvent{OrderID: id, CustomerID: "c", Result: domain.ResultAlreadyCancelled}))
	assert.Equal(t, []string{id, id}, repo.reversed, "a repeated cancel reverses again (idempotent in the repository)")
	assert.Contains(t, logs.String(), "already reversed")
	assert.Len(t, ch.sent, 1, "but sends nothing")

	repo.reversal = domain.Reversal{}
	require.NoError(t, s.OrderCancelled(ctx, domain.OrderEvent{OrderID: uuid.NewString(), CustomerID: "c", Result: domain.ResultCancelled}))
	assert.Contains(t, logs.String(), "no loyalty points to reverse")

	require.NoError(t, s.OrderCancelled(ctx, domain.OrderEvent{OrderID: id, Result: "not_found"}))
	assert.Len(t, repo.reversed, 3, "an unknown order reverses nothing")
}

func TestOrderCancelled_ReversesEvenWithoutACustomerId(t *testing.T) {
	s, repo, ch := setup()
	repo.reversal = domain.Reversal{Found: true, Applied: true, Points: 5}
	require.NoError(t, s.OrderCancelled(context.Background(), domain.OrderEvent{OrderID: uuid.NewString(), Result: domain.ResultCancelled}))
	assert.Len(t, repo.reversed, 1, "the ledger knows the customer of the accrual")
	assert.Empty(t, ch.sent, "but there is no one to notify")
}

func TestOrderCancelled_ReversalFailuresAreRetried(t *testing.T) {
	s, repo, ch := setup()
	repo.reverseErr = errors.New("db")
	e := domain.OrderEvent{OrderID: uuid.NewString(), CustomerID: "c", Result: domain.ResultCancelled}
	assert.EqualError(t, s.OrderCancelled(context.Background(), e), "db")
	assert.Empty(t, ch.sent, "no notification before the points are safe")
	assert.ErrorIs(t, s.OrderCancelled(context.Background(), domain.OrderEvent{OrderID: "nope", Result: domain.ResultAlreadyCancelled}), domain.ErrInvalidEvent)
}

func TestRedeem(t *testing.T) {
	ctx := context.Background()
	s, repo, _ := setup()
	logs := captureLog(t)

	repo.redeemAs = true
	discount, err := s.Redeem(ctx, "c1", 40, "ref-1", "100.00", "EUR")
	require.NoError(t, err)
	assert.Equal(t, "0.40", discount, "the default point value is 0.01")
	assert.Equal(t, []string{"c1/40/ref-1"}, repo.redeemed)
	assert.NotContains(t, logs.String(), "already applied")

	repo.redeemAs = false
	_, err = s.Redeem(ctx, "c1", 40, "ref-1", "100.00", "EUR")
	require.NoError(t, err, "a repeat is not an error")
	assert.Contains(t, logs.String(), "redemption already applied")

	repo.redeemErr = domain.ErrInsufficientPoints
	_, err = s.Redeem(ctx, "c1", 400, "ref-2", "100.00", "EUR")
	assert.ErrorIs(t, err, domain.ErrInsufficientPoints)

	before := len(repo.redeemed)
	for name, call := range map[string]func() error{
		"no customer":    func() error { _, err := s.Redeem(ctx, "", 1, "r", "10", "EUR"); return err },
		"zero points":    func() error { _, err := s.Redeem(ctx, "c", 0, "r", "10", "EUR"); return err },
		"negative":       func() error { _, err := s.Redeem(ctx, "c", -5, "r", "10", "EUR"); return err },
		"no reference":   func() error { _, err := s.Redeem(ctx, "c", 1, "", "10", "EUR"); return err },
		"long reference": func() error { _, err := s.Redeem(ctx, "c", 1, strings.Repeat("r", 129), "10", "EUR"); return err },
		"no amount":      func() error { _, err := s.Redeem(ctx, "c", 1, "r", "", "EUR"); return err },
		"zero amount":    func() error { _, err := s.Redeem(ctx, "c", 1, "r", "0", "EUR"); return err },
		"bad amount":     func() error { _, err := s.Redeem(ctx, "c", 1, "r", "1e3", "EUR"); return err },
		"no currency":    func() error { _, err := s.Redeem(ctx, "c", 1, "r", "10", ""); return err },
		"lowercase":      func() error { _, err := s.Redeem(ctx, "c", 1, "r", "10", "eur"); return err },
	} {
		assert.ErrorIs(t, call(), domain.ErrInvalidRequest, name)
	}
	assert.Len(t, repo.redeemed, before, "nothing reaches the repository")
	repo.redeemErr = nil
	_, err = s.Redeem(ctx, "c", 1, strings.Repeat("r", 128), "10", "EUR")
	assert.NoError(t, err, "128 characters is allowed")
}

func TestRedeem_PointsMayPayForTheConfiguredShareOfTheOrderOnly(t *testing.T) {
	ctx := context.Background()
	s, repo, _ := setup() // 1 point = 0.01, at most 50%
	repo.redeemAs = true

	_, err := s.Redeem(ctx, "c", 5001, "r1", "100.00", "EUR")
	assert.ErrorIs(t, err, domain.ErrRedemptionTooLarge, "5001 points are 50.01 of a 100.00 order")
	assert.Empty(t, repo.redeemed, "refused before the balance is touched")
	discount, err := s.Redeem(ctx, "c", 5000, "r2", "100.00", "EUR")
	require.NoError(t, err, "exactly half is allowed")
	assert.Equal(t, "50.00", discount)

	limit, err := s.RedemptionLimit("100.00", "EUR")
	require.NoError(t, err)
	assert.Equal(t, domain.RedemptionLimit{MaxPoints: 5000, MaxDiscount: "50.00"}, limit)
	_, err = s.RedemptionLimit("-1", "EUR")
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)

	cfg, repo2, _, _ := setupCustomers(WithRules(domain.Rules{PointValueMicro: 50_000, MaxShareBP: 2_500}))
	repo2.redeemAs = true
	_, err = cfg.Redeem(ctx, "c", 501, "r", "100.00", "EUR")
	assert.ErrorIs(t, err, domain.ErrRedemptionTooLarge, "a quarter of 100.00 at 0.05 a point is 500 points")
	discount, err = cfg.Redeem(ctx, "c", 500, "r", "100.00", "EUR")
	require.NoError(t, err)
	assert.Equal(t, "25.00", discount)
}

func TestRedeem_DiscountIsRoundedDownToTheCurrencyMinorUnit(t *testing.T) {
	ctx := context.Background()
	s, repo, _, _ := setupCustomers(WithRules(domain.Rules{PointValueMicro: 1_234, MaxShareBP: 10_000}))
	repo.redeemAs = true

	discount, err := s.Redeem(ctx, "c", 810, "r-eur", "1000", "EUR")
	require.NoError(t, err)
	assert.Equal(t, "0.99", discount, "0.99954 rounded down, not up to 1.00")
	discount, err = s.Redeem(ctx, "c", 810_000, "r-jpy", "1000000", "JPY")
	require.NoError(t, err)
	assert.Equal(t, "999", discount, "yen has no minor unit: 999.54 is 999")
	discount, err = s.Redeem(ctx, "c", 810, "r-kwd", "1000", "KWD")
	require.NoError(t, err)
	assert.Equal(t, "0.999", discount, "Kuwaiti dinar has three")

	limit, err := s.RedemptionLimit("1000000", "JPY")
	require.NoError(t, err)
	assert.Equal(t, domain.RedemptionLimit{MaxPoints: 810_372_771, MaxDiscount: "999999"}, limit)
}

func TestExpirePoints(t *testing.T) {
	ctx := context.Background()
	s, repo, _ := setup()
	repo.due = [][]domain.Transaction{{{ID: "a"}, {ID: "b"}}}
	repo.expireTakes = map[string]int64{"a": 10, "b": 5}

	total, err := s.ExpirePoints(ctx)
	require.NoError(t, err)
	assert.Equal(t, int64(15), total)
	assert.Equal(t, []string{"a", "b"}, repo.expired)

	total, err = s.ExpirePoints(ctx)
	require.NoError(t, err)
	assert.Zero(t, total, "nothing due")
}

func TestExpirePoints_ContinuesWithTheNextBatchOnlyWhileItTakesPoints(t *testing.T) {
	s, repo, _ := setup()
	full := make([]domain.Transaction, expireBatch)
	repo.expireTakes = map[string]int64{}
	for i := range full {
		full[i] = domain.Transaction{ID: fmt.Sprint("lot", i)}
		repo.expireTakes[full[i].ID] = 1
	}
	repo.due = [][]domain.Transaction{full, {{ID: "last"}}}
	repo.expireTakes["last"] = 7
	total, err := s.ExpirePoints(context.Background())
	require.NoError(t, err)
	assert.Equal(t, int64(expireBatch+7), total, "a full batch is followed by the next read")

	// A full batch that took nothing (every lot was spent meanwhile) must not loop forever.
	s, repo, _ = setup()
	repo.due = [][]domain.Transaction{full, full, full}
	repo.expireTakes = map[string]int64{}
	total, err = s.ExpirePoints(context.Background())
	require.NoError(t, err)
	assert.Zero(t, total)
	assert.Len(t, repo.due, 2, "stopped after the first empty-handed batch")
}

func TestExpirePoints_Failures(t *testing.T) {
	ctx := context.Background()
	s, repo, _ := setup()
	repo.dueErr = errors.New("db")
	_, err := s.ExpirePoints(ctx)
	assert.EqualError(t, err, "db")

	s, repo, _ = setup()
	repo.due = [][]domain.Transaction{{{ID: "a"}}}
	repo.expireErr = errors.New("expire")
	_, err = s.ExpirePoints(ctx)
	assert.EqualError(t, err, "1 loyalty lot(s) failed to expire, the rest were swept; first failure: lot a: expire")

	s, repo, _ = setup()
	repo.due = [][]domain.Transaction{{{ID: "a"}}}
	s.tm = fakeTM{err: errors.New("tx")}
	_, err = s.ExpirePoints(ctx)
	assert.ErrorContains(t, err, "lot a: tx")

	// A cancelled sweep stops at once instead of walking every lot.
	s, repo, _ = setup()
	repo.due = [][]domain.Transaction{{{ID: "a"}, {ID: "b"}}}
	repo.expireErr = context.Canceled
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = s.ExpirePoints(cctx)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []string{"a"}, repo.expired)
}

func TestExpirePoints_APoisonLotDoesNotBlockTheLotsAfterIt(t *testing.T) {
	ctx := context.Background()
	s, repo, _ := setup()
	repo.due = [][]domain.Transaction{{{ID: "poison"}, {ID: "a"}, {ID: "b"}}}
	repo.expireErrOf = map[string]error{"poison": errors.New("order_type_key")}
	repo.expireTakes = map[string]int64{"a": 10, "b": 5}

	total, err := s.ExpirePoints(ctx)
	assert.Equal(t, int64(15), total, "the good lots after the failing one expired")
	assert.Equal(t, []string{"poison", "a", "b"}, repo.expired, "the poison lot was tried once")
	require.Error(t, err, "the failure is reported")
	assert.ErrorContains(t, err, "1 loyalty lot(s) failed")
	assert.ErrorContains(t, err, "lot poison: order_type_key")
}

func TestExpirePoints_PagesPastPoisonLotsWithoutRetryingThem(t *testing.T) {
	ctx := context.Background()
	s, repo, _ := setup()
	full := make([]domain.Transaction, expireBatch)
	repo.expireErrOf = map[string]error{}
	for i := range full {
		full[i] = domain.Transaction{ID: fmt.Sprint("p", i)}
	}
	// A full batch of which one fails and the rest take nothing: the next read must go on, and
	// must leave the failed lot out.
	repo.due = [][]domain.Transaction{full, {{ID: "good"}}}
	repo.expireErrOf["p0"] = errors.New("boom")
	repo.expireTakes = map[string]int64{"good": 7}
	total, err := s.ExpirePoints(ctx)
	assert.Equal(t, int64(7), total)
	assert.ErrorContains(t, err, "1 loyalty lot(s) failed")
	require.Len(t, repo.dueSkips, 2)
	assert.Empty(t, repo.dueSkips[0])
	assert.Equal(t, []string{"p0"}, repo.dueSkips[1])
	assert.Equal(t, 1, countOf(repo.expired, "p0"), "never retried in the same sweep")
}

func TestExpirePoints_GivesUpAfterTooManyFailingLots(t *testing.T) {
	ctx := context.Background()
	s, repo, _ := setup()
	lots := make([]domain.Transaction, expireBatch)
	repo.expireErrOf = map[string]error{}
	for i := range lots {
		lots[i] = domain.Transaction{ID: fmt.Sprint("p", i)}
		repo.expireErrOf[lots[i].ID] = errors.New("boom")
	}
	repo.due = [][]domain.Transaction{lots, lots}
	total, err := s.ExpirePoints(ctx)
	assert.Zero(t, total)
	assert.ErrorContains(t, err, fmt.Sprintf("%d loyalty lot(s) failed", maxExpireFailures))
	assert.Len(t, repo.expired, maxExpireFailures, "bounded: no more tries after the limit")
	assert.Len(t, repo.due, 1, "no further read")
}

func countOf(xs []string, x string) int {
	n := 0
	for _, v := range xs {
		if v == x {
			n++
		}
	}
	return n
}

func TestLedgerReads(t *testing.T) {
	ctx := context.Background()
	s, repo, _ := setup()
	repo.txs = []domain.Transaction{{ID: "t1"}}

	got, total, err := s.ListTransactions(ctx, "c1", 0, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	assert.Len(t, got, 1)
	_, _, err = s.ListTransactions(ctx, "", 0, 10)
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)

	one, err := s.GetTransaction(ctx, uuid.NewString())
	require.NoError(t, err)
	assert.Equal(t, "t", one.ID)
	_, err = s.GetTransaction(ctx, "nope")
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestOrderCompleted_AB2CItemOfUnknownVATEarnsNothingAndIsDeadLettered(t *testing.T) {
	logs := captureLog(t)
	for name, items := range map[string]string{
		"recurring entry without taxRate": `[{"id": "i1", "offeringId": "off-1", "quantity": 1, "itemPrice": [{"priceType": "recurring", "unitPrice": 10}]}]`,
		"null taxRate":                    `[{"id": "i1", "itemPrice": [{"priceType": "recurring", "unitPrice": 10, "taxRate": null}]}]`,
		"unitAmount only":                 `[{"id": "i1", "unitAmount": 10}]`,
		"one of two items":                `[{"id": "i0", "unitAmount": 5, "itemPrice": [{"priceType": "recurring", "unitPrice": 5, "taxRate": 0.2}]}, {"id": "i1", "unitAmount": 10}]`,
	} {
		s, repo, ch, _ := setupCustomers()
		e := event(items)
		err := s.OrderCompleted(context.Background(), e)
		assert.ErrorIs(t, err, domain.ErrInvalidEvent, name)
		assert.Empty(t, repo.accruals, "%s: never credited on a guessed 0%% VAT", name)
		assert.Empty(t, repo.balances, name)
		require.Len(t, ch.sent, 1, "%s: the customer is still notified", name)
		assert.Equal(t, domain.TypeOrderCompleted, ch.sent[0].Type, name)
		assert.Contains(t, logs.String(), e.OrderID, name)
	}
	assert.Contains(t, logs.String(), "loyalty points not credited")
	assert.Contains(t, logs.String(), "item i1")
	assert.NotContains(t, logs.String(), "loyalty points accrued")
}

func TestOrderCompleted_AKnownVATRateIsKeptAndB2BStaysNet(t *testing.T) {
	zero := `[{"unitAmount": 10, "itemPrice": [{"priceType": "recurring", "unitPrice": 10, "taxRate": 0}]}]`
	s, repo, _, _ := setupCustomers()
	require.NoError(t, s.OrderCompleted(context.Background(), event(zero)))
	assert.Equal(t, int64(10), repo.balances["cust-1"], "an explicit 0 is a known rate")

	noRate := `[{"unitAmount": 10}, {"itemPrice": [{"priceType": "recurring", "unitPrice": 5}]}]`
	s, repo, _, cs := setupCustomers()
	cs.partyType = "Organization"
	require.NoError(t, s.OrderCompleted(context.Background(), event(noRate)))
	assert.Equal(t, int64(15), repo.balances["cust-1"], "B2B counts net and never reads taxRate")
}

func billEvent() domain.BillEvent {
	return domain.BillEvent{
		BillID: uuid.NewString(), CustomerID: "cust-1", Period: "2026-12", Currency: "EUR",
		Gross: "349.78", AmountDue: "217.80", BillDate: "2026-12-25T10:00:00Z",
	}
}

func TestBillIssued_SendsOneNotificationPerBillWhateverTheDeliveries(t *testing.T) {
	s, repo, ch := setup()
	e := billEvent()

	for i := 0; i < 4; i++ {
		require.NoError(t, s.BillIssued(context.Background(), e), "delivery %d", i+1)
	}

	require.Len(t, ch.sent, 1, "the customer is told once, however often the event is delivered")
	m := ch.sent[0]
	assert.Equal(t, domain.TypeBillIssued, m.Type)
	assert.Equal(t, "cust-1", m.CustomerID)
	assert.Equal(t, e.BillID, m.BillID)
	assert.Empty(t, m.OrderID)
	assert.Equal(t, "New bill", m.Subject)
	assert.Contains(t, m.Content, e.BillID, "the bill id is the customer's reference")
	assert.Contains(t, m.Content, "2026-12")
	assert.Contains(t, m.Content, "349.78 EUR")
	assert.Contains(t, m.Content, "217.80 EUR")
	assert.Contains(t, m.Content, "2026-12-25T10:00:00Z")
	require.Len(t, repo.messages, 1)
	assert.Equal(t, domain.StateCompleted, repo.messages[0].State)
	assert.Equal(t, now, *repo.messages[0].SendTime)
}

func TestBillIssued_EachBillGetsItsOwnNotification(t *testing.T) {
	s, _, ch := setup()
	first, second := billEvent(), billEvent()

	require.NoError(t, s.BillIssued(context.Background(), first))
	require.NoError(t, s.BillIssued(context.Background(), second))
	require.NoError(t, s.BillIssued(context.Background(), first))

	require.Len(t, ch.sent, 2)
	assert.NotEqual(t, ch.sent[0].BillID, ch.sent[1].BillID)
}

func TestBillIssued_ResendsAMessageTheChannelFailedOnAndGivesUpAtTheCeiling(t *testing.T) {
	s, repo, ch := setup()
	logs := captureLog(t)
	e := billEvent()
	ch.err = errors.New("channel down for jane@example.com")

	for i := 1; i < domain.MaxSendAttempts; i++ {
		require.Error(t, s.BillIssued(context.Background(), e), "attempt %d is retried", i)
		assert.Equal(t, domain.StateInitial, repo.messages[0].State)
	}
	require.NoError(t, s.BillIssued(context.Background(), e), "the last attempt gives up and acknowledges")
	assert.Equal(t, domain.StateFailed, repo.messages[0].State)
	assert.Contains(t, logs.String(), "left for an operator")
	assert.Contains(t, logs.String(), e.BillID, "an operator finds the bill by its id")
	assert.Contains(t, logs.String(), `"billId"`)
	assert.NotContains(t, logs.String(), "jane@example.com")
	assert.NotContains(t, logs.String(), `"orderId"`)

	ch.err = nil
	require.NoError(t, s.BillIssued(context.Background(), e))
	assert.Empty(t, ch.sent, "a failed message is not sent by an event")
}

func TestBillIssued_ASendThatFailedOnceIsSentByTheRedelivery(t *testing.T) {
	s, repo, ch := setup()
	e := billEvent()
	ch.err = errors.New("channel down")
	require.Error(t, s.BillIssued(context.Background(), e))

	ch.err = nil
	require.NoError(t, s.BillIssued(context.Background(), e))

	require.Len(t, ch.sent, 1)
	assert.Len(t, repo.messages, 1)
	assert.Equal(t, domain.StateCompleted, repo.messages[0].State)
}

func TestBillIssued_RefusesAnEventItCannotBuildANoticeFromAndWritesNothing(t *testing.T) {
	s, repo, ch := setup()
	bad := billEvent()
	bad.BillID = "nope"

	assert.ErrorIs(t, s.BillIssued(context.Background(), bad), domain.ErrInvalidEvent)

	assert.Empty(t, repo.messages)
	assert.Empty(t, ch.sent)
}

func TestBillIssued_StorageFailuresAreReturnedForRedelivery(t *testing.T) {
	s, repo, _ := setup()
	repo.createErr = errors.New("db")
	assert.EqualError(t, s.BillIssued(context.Background(), billEvent()), "db")
}

// stored puts a message in the given state in the repository and returns it.
func stored(repo *fakeRepo, state string, attempts int) domain.Message {
	m := domain.NewMessage(domain.TypeOrderCreated, "cust-1", uuid.NewString(), now)
	m.State, m.Attempts = state, attempts
	repo.messages = append(repo.messages, m)
	return m
}

func TestResend_SendsAFailedOrInitialMessageOnceAndResetsItsAttempts(t *testing.T) {
	for _, state := range []string{domain.StateFailed, domain.StateInitial} {
		s, repo, ch := setup()
		m := stored(repo, state, 3)

		got, err := s.Resend(context.Background(), m.ID)

		require.NoError(t, err, state)
		require.Len(t, ch.sent, 1, state)
		assert.Equal(t, m.ID, ch.sent[0].ID)
		assert.Equal(t, domain.StateCompleted, got.State)
		assert.Zero(t, got.Attempts)
		assert.Equal(t, now, *got.SendTime)
		assert.Equal(t, domain.StateCompleted, repo.messages[0].State)
		assert.Zero(t, repo.messages[0].Attempts, "reset")
	}
}

func TestResend_ACompletedMessageIsReturnedAndNotSent(t *testing.T) {
	s, repo, ch := setup()
	m := stored(repo, domain.StateCompleted, 0)

	got, err := s.Resend(context.Background(), m.ID)

	require.NoError(t, err)
	assert.Equal(t, m.ID, got.ID)
	assert.Empty(t, ch.sent)
	assert.Empty(t, repo.completed)
}

func TestResend_AChannelRefusalLeavesTheMessageFailedWithOneAttempt(t *testing.T) {
	s, repo, ch := setup()
	logs := captureLog(t)
	ch.err = errors.New("dave@example.com bounced")
	m := stored(repo, domain.StateFailed, 3)

	got, err := s.Resend(context.Background(), m.ID)

	assert.ErrorIs(t, err, domain.ErrSendFailed)
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, 1, got.Attempts)
	assert.Equal(t, domain.StateFailed, repo.messages[0].State)
	assert.Equal(t, 1, repo.messages[0].Attempts)
	assert.Contains(t, logs.String(), "resend refused by the channel")
	assert.NotContains(t, logs.String(), "dave@example.com", "the channel's cause may hold a contact")
}

func TestResend_Failures(t *testing.T) {
	ctx := context.Background()
	t.Run("an id that is no uuid is unknown", func(t *testing.T) {
		s, _, _ := setup()
		_, err := s.Resend(ctx, "nope")
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})
	t.Run("an unknown message", func(t *testing.T) {
		s, _, ch := setup()
		_, err := s.Resend(ctx, uuid.NewString())
		assert.ErrorIs(t, err, domain.ErrNotFound)
		assert.Empty(t, ch.sent)
	})
	t.Run("another resend holds it", func(t *testing.T) {
		s, repo, ch := setup()
		repo.lockErr = domain.ErrResendInProgress
		_, err := s.Resend(ctx, uuid.NewString())
		assert.ErrorIs(t, err, domain.ErrResendInProgress)
		assert.Empty(t, ch.sent)
	})
	t.Run("completing it fails", func(t *testing.T) {
		s, repo, _ := setup()
		repo.completeErr = errors.New("db")
		m := stored(repo, domain.StateFailed, 3)
		_, err := s.Resend(ctx, m.ID)
		assert.EqualError(t, err, "db")
	})
	t.Run("recording the refusal fails", func(t *testing.T) {
		s, repo, ch := setup()
		ch.err = errors.New("down")
		repo.failResErr = errors.New("db")
		m := stored(repo, domain.StateFailed, 3)
		_, err := s.Resend(ctx, m.ID)
		assert.EqualError(t, err, "db")
	})
	t.Run("the transaction fails", func(t *testing.T) {
		s, _, _ := setup()
		s.tm = fakeTM{err: errors.New("tx")}
		_, err := s.Resend(ctx, uuid.NewString())
		assert.EqualError(t, err, "tx")
	})
}

func TestDeliver_WaitsForAHolderThatSettlesWithinTheLockWait(t *testing.T) {
	s, repo, ch := setup()
	repo.lockErr = domain.ErrResendInProgress
	var slept []time.Duration
	s.sleep = func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		if len(slept) == 3 {
			repo.lockErr = nil // the holder committed
			repo.lockState = domain.StateCompleted
		}
		return nil
	}

	require.NoError(t, s.OrderCreated(context.Background(), event("")))

	assert.Equal(t, []time.Duration{DefaultLockPoll, DefaultLockPoll, DefaultLockPoll}, slept)
	assert.Empty(t, ch.sent, "the holder sent it")
}

func TestDeliver_GivesUpAfterTheLockWaitWithTheTransientError(t *testing.T) {
	s, repo, ch, _ := setupCustomers(WithLockWait(time.Second, 250*time.Millisecond))
	clock := now
	s.now = func() time.Time { return clock }
	repo.lockErr = domain.ErrResendInProgress
	var slept time.Duration
	s.sleep = func(_ context.Context, d time.Duration) error {
		if d <= 0 { // the deadline check let a spent bound through: fail now instead of spinning
			t.Fatalf("asked to pause %v at %v into a %v bound", d, clock.Sub(now), time.Second)
		}
		slept += d
		clock = clock.Add(d)
		return nil
	}

	err := s.OrderCreated(context.Background(), event(""))

	assert.ErrorIs(t, err, domain.ErrResendInProgress)
	assert.Equal(t, time.Second, slept, "waited the whole bound, no more")
	assert.Empty(t, ch.sent)
}

// The time a lock query takes counts against the bound, and the last pause is cut to what is left.
func TestDeliver_TheLockWaitCountsQueryTimeAndIsExact(t *testing.T) {
	s, repo, _, _ := setupCustomers(WithLockWait(time.Second, 300*time.Millisecond))
	clock := now
	s.now = func() time.Time { return clock }
	repo.lockErr = domain.ErrResendInProgress
	queries := 0
	repo.lockHook = func() { queries++; clock = clock.Add(100 * time.Millisecond) }
	var slept []time.Duration
	s.sleep = func(_ context.Context, d time.Duration) error {
		if d <= 0 { // the deadline check let a spent bound through: fail now instead of spinning
			t.Fatalf("asked to pause %v at %v into a %v bound", d, clock.Sub(now), time.Second)
		}
		slept = append(slept, d)
		clock = clock.Add(d)
		return nil
	}

	err := s.OrderCreated(context.Background(), event(""))

	assert.ErrorIs(t, err, domain.ErrResendInProgress)
	assert.Equal(t, 4, queries)
	assert.Equal(t, []time.Duration{300 * time.Millisecond, 300 * time.Millisecond, 100 * time.Millisecond}, slept,
		"the last pause is cut to the time left")
	assert.Equal(t, 1100*time.Millisecond, clock.Sub(now), "only the final query runs past the bound, by its own time")
}

func TestDeliver_TheWaitIsLongerThanASend(t *testing.T) {
	assert.Greater(t, DefaultLockWait, DefaultSendTimeout)
	assert.Less(t, DefaultLockWait, ConsumerMessageTimeout, "below the consumer message timeout")
}

func TestDeliver_ACancelledWaitStops(t *testing.T) {
	s, repo, _ := setup()
	repo.lockErr = domain.ErrResendInProgress
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := s.OrderCreated(ctx, event(""))

	assert.ErrorIs(t, err, context.Canceled)
}

func TestSleepCtx(t *testing.T) {
	require.NoError(t, sleepCtx(context.Background(), time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	assert.ErrorIs(t, sleepCtx(ctx, time.Hour), context.Canceled)
}
