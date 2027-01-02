package usecase

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/customer-engagement/internal/core/domain"
)

// trace records the order of transactions, repository writes and sends.
type trace struct{ steps []string }

func (t *trace) add(s string) { t.steps = append(t.steps, s) }

type traceTM struct {
	t     *trace
	inTx  *bool
	inner fakeTM
}

func (m traceTM) Run(ctx context.Context, fn func(context.Context) error) error {
	m.t.add("begin")
	*m.inTx = true
	// A cancelled context cannot run a transaction, as with the real manager.
	err := ctx.Err()
	if err == nil {
		err = m.inner.Run(ctx, fn)
	}
	*m.inTx = false
	m.t.add("end")
	return err
}

type traceRepo struct {
	*fakeRepo
	t *trace
}

func (r traceRepo) ClaimMessage(ctx context.Context, id string, at time.Time) error {
	r.t.add("claim")
	return r.fakeRepo.ClaimMessage(ctx, id, at)
}
func (r traceRepo) MarkMessageSent(ctx context.Context, id string, at, c time.Time) error {
	r.t.add("mark")
	return r.fakeRepo.MarkMessageSent(ctx, id, at, c)
}
func (r traceRepo) RecordSendFailure(ctx context.Context, id string, at time.Time, c int) (string, error) {
	r.t.add("fail")
	return r.fakeRepo.RecordSendFailure(ctx, id, at, c)
}
func (r traceRepo) CompleteResend(ctx context.Context, id string, at, c time.Time) error {
	r.t.add("complete")
	return r.fakeRepo.CompleteResend(ctx, id, at, c)
}
func (r traceRepo) FailResend(ctx context.Context, id string, c time.Time) error {
	r.t.add("failResend")
	return r.fakeRepo.FailResend(ctx, id, c)
}

// spyChannel notes when it is called, whether a transaction was open and what state the stored
// message was in.
type spyChannel struct {
	t         *trace
	inTx      *bool
	repo      *fakeRepo
	err       error
	sends     int
	openTx    bool
	stateSeen string
	onSend    func()
}

func (c *spyChannel) Send(_ context.Context, m domain.Message) error {
	c.t.add("send")
	c.sends++
	c.openTx = *c.inTx
	for _, s := range c.repo.messages {
		if s.ID == m.ID {
			c.stateSeen = s.State
		}
	}
	if c.onSend != nil {
		c.onSend()
	}
	return c.err
}

func tracedService() (*Service, *fakeRepo, *spyChannel, *trace) {
	t, inTx := &trace{}, new(bool)
	repo := newFakeRepo()
	ch := &spyChannel{t: t, inTx: inTx, repo: repo}
	s := New(traceRepo{repo, t}, traceTM{t: t, inTx: inTx}, ch, &fakeCustomers{partyType: "Organization"})
	s.now = func() time.Time { return now }
	return s, repo, ch, t
}

func TestDeliver_TheClaimIsCommittedBeforeTheSendAndTheSendHoldsNoTransaction(t *testing.T) {
	s, repo, ch, tr := tracedService()

	require.NoError(t, s.OrderCreated(context.Background(), event("")))

	assert.Equal(t, []string{"begin", "claim", "end", "send", "begin", "mark", "end"}, tr.steps)
	assert.False(t, ch.openTx, "no row lock or pooled connection is held while the provider answers")
	assert.Equal(t, domain.StateInProgress, ch.stateSeen, "the message is claimed when the channel is called")
	assert.Equal(t, domain.StateCompleted, repo.messages[0].State)
	assert.Equal(t, domain.ChannelLog, repo.messages[0].ChannelType)
}

func TestDeliver_ARefusedSendReleasesTheClaimForTheNextAttempt(t *testing.T) {
	s, repo, ch, tr := tracedService()
	ch.err = errors.New("down")
	e := event("")

	require.Error(t, s.OrderCreated(context.Background(), e))

	assert.Equal(t, []string{"begin", "claim", "end", "send", "begin", "fail", "end"}, tr.steps)
	assert.Equal(t, domain.StateInitial, repo.messages[0].State, "initial again: the retry may claim it")
	assert.Nil(t, repo.messages[0].ClaimedAt)
	assert.Equal(t, 1, repo.messages[0].Attempts)

	ch.err = nil
	require.NoError(t, s.OrderCreated(context.Background(), domain.OrderEvent{OrderID: repo.messages[0].OrderID, CustomerID: "cust-1"}))
	assert.Equal(t, 2, ch.sends)
	assert.Equal(t, domain.StateCompleted, repo.messages[0].State)
}

// The crash between the send and the mark: the settle transaction never happens. The redelivery
// must not send again.
func TestDeliver_ACrashBetweenTheSendAndTheMarkNeverSendsTwice(t *testing.T) {
	s, repo, ch, _ := tracedService()
	logs := captureLog(t)
	e := event("")
	repo.markErr = errors.New("connection lost")

	err := s.OrderCreated(context.Background(), e)

	assert.EqualError(t, err, "connection lost")
	assert.Equal(t, 1, ch.sends)
	assert.Equal(t, domain.StateInProgress, repo.messages[0].State, "claimed and never settled")
	assert.Contains(t, logs.String(), "not settled")
	assert.Contains(t, logs.String(), `"sent":true`)

	repo.markErr = nil
	require.NoError(t, s.OrderCreated(context.Background(), domain.OrderEvent{OrderID: e.OrderID, CustomerID: "cust-1"}), "redelivered")
	assert.Equal(t, 1, ch.sends, "an inProgress message is sent by no event")
	assert.Equal(t, domain.StateInProgress, repo.messages[0].State)
}

func TestDeliver_ARefusedSendThatCannotBeRecordedStaysClaimed(t *testing.T) {
	s, repo, ch, _ := tracedService()
	ch.err = errors.New("down")
	repo.failErr = errors.New("db")

	assert.EqualError(t, s.OrderCreated(context.Background(), event("")), "db")
	assert.Equal(t, domain.StateInProgress, repo.messages[0].State)
}

func TestDeliver_TheOutcomeIsRecordedEvenWhenTheEventIsCancelledDuringTheSend(t *testing.T) {
	s, repo, ch, _ := tracedService()
	ctx, cancel := context.WithCancel(context.Background())
	ch.onSend = cancel // a shutdown arrives while the provider is answering

	require.NoError(t, s.OrderCreated(ctx, event("")))

	assert.Equal(t, domain.StateCompleted, repo.messages[0].State, "a sent message is marked sent whatever the event's context")
}

func TestDeliver_AClaimThatFailsSendsNothing(t *testing.T) {
	s, repo, ch, _ := tracedService()
	repo.claimErr = errors.New("db")

	assert.EqualError(t, s.OrderCreated(context.Background(), event("")), "db")
	assert.Zero(t, ch.sends)
}

func TestWithChannelType_IsRecordedOnTheMessages(t *testing.T) {
	s, repo, _, _ := setupCustomers(WithChannelType(domain.ChannelEmail))
	require.NoError(t, s.OrderCreated(context.Background(), event("")))
	assert.Equal(t, domain.ChannelEmail, repo.messages[0].ChannelType)
}

func TestResend_ClaimsBeforeTheSendAndSendsOutsideTheTransaction(t *testing.T) {
	s, repo, ch, tr := tracedService()
	m := stored(repo, domain.StateFailed, 3)

	_, err := s.Resend(context.Background(), m.ID)

	require.NoError(t, err)
	assert.Equal(t, []string{"begin", "claim", "end", "send", "begin", "complete", "end"}, tr.steps)
	assert.False(t, ch.openTx)
	assert.Equal(t, domain.StateInProgress, ch.stateSeen)
}

func TestResend_ARefusalIsSettledAfterTheSend(t *testing.T) {
	s, repo, ch, tr := tracedService()
	ch.err = errors.New("down")
	m := stored(repo, domain.StateInitial, 0)

	_, err := s.Resend(context.Background(), m.ID)

	assert.ErrorIs(t, err, domain.ErrSendFailed)
	assert.Equal(t, []string{"begin", "claim", "end", "send", "begin", "failResend", "end"}, tr.steps)
}

func TestResend_AnInProgressMessageIsLeftToItsSenderUntilTheClaimIsStale(t *testing.T) {
	fresh, stale := now.Add(-time.Minute), now.Add(-domain.StaleClaim-time.Second)
	tests := []struct {
		name      string
		claimedAt *time.Time
		sends     bool
	}{
		{"a fresh claim", &fresh, false},
		{"a claim of unknown age", nil, false},
		{"a stale claim (the sender died)", &stale, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, repo, ch := setup()
			m := stored(repo, domain.StateInProgress, 0)
			repo.messages[0].ClaimedAt = tt.claimedAt

			got, err := s.Resend(context.Background(), m.ID)

			if !tt.sends {
				assert.ErrorIs(t, err, domain.ErrResendInProgress)
				assert.Empty(t, ch.sent)
				assert.Empty(t, repo.claimed)
				return
			}
			require.NoError(t, err)
			assert.Len(t, ch.sent, 1)
			assert.Equal(t, domain.StateCompleted, got.State)
		})
	}
}

func TestResend_AClaimThatFailsSendsNothing(t *testing.T) {
	s, repo, ch := setup()
	m := stored(repo, domain.StateFailed, 3)
	repo.claimErr = errors.New("db")

	_, err := s.Resend(context.Background(), m.ID)

	assert.EqualError(t, err, "db")
	assert.Empty(t, ch.sent)
}

func TestResend_TheOutcomeIsRecordedEvenWhenTheRequestIsCancelledDuringTheSend(t *testing.T) {
	s, repo, ch, _ := tracedService()
	m := stored(repo, domain.StateFailed, 3)
	ctx, cancel := context.WithCancel(context.Background())
	ch.onSend = cancel

	_, err := s.Resend(ctx, m.ID)

	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, repo.messages[0].State)
}

// takeOver is an operator's resend taking the claim over while the first sender is frozen in its
// send: the claim is replaced by a later one, as Resend does for a claim older than StaleClaim.
func takeOver(repo *fakeRepo) func() {
	return func() {
		later := now.Add(domain.StaleClaim + time.Minute)
		repo.messages[0].State, repo.messages[0].ClaimedAt = domain.StateInProgress, &later
	}
}

func TestDeliver_ALateSettleAfterATakeoverChangesNothing(t *testing.T) {
	for _, sendErr := range []error{nil, errors.New("down")} {
		s, repo, ch, _ := tracedService()
		logs := captureLog(t)
		ch.err, ch.onSend = sendErr, takeOver(repo)

		require.NoError(t, s.OrderCreated(context.Background(), event("")), "the event is done: the takeover settles it")

		m := repo.messages[0]
		assert.Equal(t, domain.StateInProgress, m.State, "the takeover's claim is kept, not overwritten")
		assert.Zero(t, m.Attempts)
		assert.Nil(t, m.SendTime)
		assert.Contains(t, logs.String(), "the claim was taken over")
	}
}

func TestResend_ALateSettleAfterATakeoverIsAnInProgressConflict(t *testing.T) {
	for _, sendErr := range []error{nil, errors.New("down")} {
		s, repo, ch, _ := tracedService()
		ch.err, ch.onSend = sendErr, takeOver(repo)
		m := stored(repo, domain.StateFailed, 3)

		_, err := s.Resend(context.Background(), m.ID)

		assert.ErrorIs(t, err, domain.ErrResendInProgress)
		assert.Equal(t, domain.StateInProgress, repo.messages[0].State)
		assert.Equal(t, 3, repo.messages[0].Attempts)
		assert.Nil(t, repo.messages[0].SendTime)
	}
}
