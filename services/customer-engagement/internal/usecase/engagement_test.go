package usecase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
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
}

func newFakeRepo() *fakeRepo { return &fakeRepo{balances: map[string]int64{}} }

func (f *fakeRepo) CreateMessage(_ context.Context, m domain.Message) (domain.Message, bool, error) {
	if f.createErr != nil {
		return domain.Message{}, false, f.createErr
	}
	for _, e := range f.messages {
		if e.OrderID == m.OrderID && e.Type == m.Type {
			return e, false, nil
		}
	}
	f.messages = append(f.messages, m)
	return m, true, nil
}

func (f *fakeRepo) MarkMessageSent(_ context.Context, id string, at time.Time) error {
	if f.markErr != nil {
		return f.markErr
	}
	for i := range f.messages {
		if f.messages[i].ID == id {
			f.messages[i].State = domain.StateCompleted
			f.messages[i].SendTime = &at
		}
	}
	f.marked = append(f.marked, id)
	return nil
}

func (f *fakeRepo) GetMessage(context.Context, string) (domain.Message, error) {
	return domain.Message{ID: "m"}, f.getErr
}

func (f *fakeRepo) ListMessages(context.Context, string, int, int) ([]domain.Message, int64, error) {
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

func (f *fakeRepo) ListAccounts(context.Context, string) ([]domain.LoyaltyAccount, error) {
	return []domain.LoyaltyAccount{{ID: "a"}}, f.listErr
}

type fakeTM struct{ err error }

func (f fakeTM) Run(ctx context.Context, fn func(context.Context) error) error {
	if f.err != nil {
		return f.err
	}
	return fn(ctx)
}

// failingTM fails the nth Run (1-based), runs the others.
type failingTM struct {
	n, calls int
}

func (f *failingTM) Run(ctx context.Context, fn func(context.Context) error) error {
	f.calls++
	if f.calls == f.n {
		return errors.New("tx failed")
	}
	return fn(ctx)
}

type fakeChannel struct {
	sent []domain.Message
	err  error
}

func (c *fakeChannel) Send(_ context.Context, m domain.Message) error {
	if c.err != nil {
		return c.err
	}
	c.sent = append(c.sent, m)
	return nil
}

var now = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

func setup() (*Service, *fakeRepo, *fakeChannel) {
	repo, ch := newFakeRepo(), &fakeChannel{}
	s := New(repo, fakeTM{}, ch)
	s.now = func() time.Time { return now }
	return s, repo, ch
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
	t.Run("the transaction that marks it sent", func(t *testing.T) {
		s, _, _ := setup()
		s.tm = &failingTM{n: 2}
		assert.EqualError(t, s.OrderCreated(context.Background(), event("")), "tx failed")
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
		assert.Empty(t, ch.sent, "no notification before the points are safe")
	})
	t.Run("notification after the points", func(t *testing.T) {
		s, repo, ch := setup()
		ch.err = errors.New("channel down")
		e := event(`[{"unitAmount": 10}]`)
		require.Error(t, s.OrderCompleted(context.Background(), e))
		ch.err = nil
		require.NoError(t, s.OrderCompleted(context.Background(), e))
		assert.Equal(t, int64(10), repo.balances["cust-1"], "the retry does not credit again")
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
