package rabbitmq

import (
	"context"
	"errors"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/party-management/internal/domain"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// The listener honours rabbitmq.IsPermanent: transient handler errors are retried under the shared
// pkg/rabbitmq policy and dead-lettered if they outlast it, permanent ones are dead-lettered at
// once, and an RPC request is answered immediately instead of being retried.

func fastRetry(maxRetries int) *Listener {
	return &Listener{retry: rabbitmq.RetryPolicy{MaxRetries: maxRetries, Backoff: time.Millisecond}}
}

// noRetryContext and noRetryListener pin "dead-lettered without a retry" by behaviour: the policy
// allows 3 retries but waits an hour before the first, and the context expires after a short
// while. A delivery wrongly classified as transient therefore sits in its backoff until the
// context ends, is aborted (ErrRetryAborted) and is left unacknowledged instead of nacked, so the
// nack assertion fails (within the timeout) rather than passing on a slow retry.
func noRetryContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	t.Cleanup(cancel)
	return ctx
}

func noRetryListener() *Listener {
	return &Listener{retry: rabbitmq.RetryPolicy{MaxRetries: 3, Backoff: time.Hour}}
}

func finalizeDelivery(acker amqp.Acknowledger) amqp.Delivery {
	return amqp.Delivery{
		Acknowledger: acker, RoutingKey: CmdPartyFinalizeDeletion,
		Headers: amqp.Table{"user": "u-1"}, Body: []byte(`{"id":"p1"}`),
	}
}

func mockPendingIndividual(repo *MockRepository) {
	repo.On("GetParty", testifymock.Anything, "p1").Return(&domain.Party{
		ID: "p1", Type: domain.PartyTypeIndividual, Status: string(domain.PartyStatusDeletionPending),
	}, nil)
}

func TestListener_HandleCommand_TransientErrorIsRetriedThenSucceeds(t *testing.T) {
	h, repo, pub := setupHandlerWithMocks()
	mockPendingIndividual(repo)
	repo.On("ErasePerson", testifymock.Anything, "p1", testifymock.Anything).Return(nil, errors.New("connection reset")).Twice()
	repo.On("ErasePerson", testifymock.Anything, "p1", testifymock.Anything).Return(domain.ErasureResult{Found: true}, nil)
	pub.On("Publish", testifymock.Anything, EventExchange, testifymock.Anything, testifymock.Anything).Return(nil)
	acker := &fakeAcker{}

	fastRetry(3).handleCommand(context.Background(), &fakeReplyPublisher{}, h, finalizeDelivery(acker))

	assert.Equal(t, 1, acker.acks)
	assert.Empty(t, acker.nacks)
	repo.AssertNumberOfCalls(t, "ErasePerson", 3)
	repo.AssertNumberOfCalls(t, "ErasePerson", 3)
}

func TestListener_HandleCommand_TransientErrorIsDeadLetteredAfterTheRetries(t *testing.T) {
	h, repo, _ := setupHandlerWithMocks()
	mockPendingIndividual(repo)
	repo.On("ErasePerson", testifymock.Anything, "p1", testifymock.Anything).Return(nil, errors.New("connection reset"))
	acker := &fakeAcker{}

	fastRetry(2).handleCommand(context.Background(), &fakeReplyPublisher{}, h, finalizeDelivery(acker))

	assert.Equal(t, []bool{false}, acker.nacks)
	assert.Zero(t, acker.acks)
	repo.AssertNumberOfCalls(t, "ErasePerson", 3) // first attempt + 2 retries
}

func TestListener_HandleCommand_PermanentErrorIsDeadLetteredWithoutRetry(t *testing.T) {
	// A missing individual row is marked rabbitmq.Permanent by loadIndividual.
	h, repo, _ := setupHandlerWithMocks()
	mockPendingIndividual(repo)
	repo.On("ErasePerson", testifymock.Anything, "p1", testifymock.Anything).Return(nil, domain.ErrNotFound)
	acker := &fakeAcker{}

	// A retry budget of 3 with a short backoff: a wrongly retried error shows as extra attempts.
	l := fastRetry(3)
	l.handleCommand(context.Background(), &fakeReplyPublisher{}, h, finalizeDelivery(acker))

	assert.Equal(t, []bool{false}, acker.nacks)
	assert.Zero(t, acker.acks)
	repo.AssertNumberOfCalls(t, "ErasePerson", 1)
}

func TestListener_HandleCommand_NonInternalErrorsAreNotRetried(t *testing.T) {
	tests := []struct {
		name    string
		headers amqp.Table
		body    string
		setup   func(*MockRepository)
		reads   int // GetParty calls expected: exactly one attempt
	}{
		{"unauthenticated", amqp.Table{"user": "u-1"}, `{"id":"p1"}`, func(*MockRepository) {}, 0},
		{"not found", authedHeaders(), `{"id":"p1"}`, func(r *MockRepository) {
			r.On("GetParty", testifymock.Anything, "p1").Return(nil, domain.ErrNotFound)
		}, 1},
		{"malformed payload", authedHeaders(), `{bad`, func(*MockRepository) {}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, repo, _ := setupHandlerWithMocks()
			tt.setup(repo)
			acker := &fakeAcker{}

			noRetryListener().handleCommand(noRetryContext(t), &fakeReplyPublisher{}, h, amqp.Delivery{
				Acknowledger: acker, RoutingKey: CmdPartyDelete, Headers: tt.headers, Body: []byte(tt.body),
			})

			assert.Equal(t, []bool{false}, acker.nacks, "nacked once, not left in a retry backoff")
			repo.AssertNumberOfCalls(t, "GetParty", tt.reads)
		})
	}
}

func TestListener_HandleCommand_RPCRequestIsAnsweredWithoutRetry(t *testing.T) {
	h, repo, _ := setupHandlerWithMocks()
	mockPendingIndividual(repo)
	repo.On("ErasePerson", testifymock.Anything, "p1", testifymock.Anything).Return(nil, errors.New("connection reset"))
	acker := &fakeAcker{}
	pub := &fakeReplyPublisher{}
	d := finalizeDelivery(acker)
	d.ReplyTo = "reply.q"

	// A retry budget of 3 with a short backoff: retrying an RPC request shows as extra attempts.
	l := fastRetry(3)
	l.handleCommand(context.Background(), pub, h, d)

	require.Len(t, pub.published, 1)
	assert.JSONEq(t, `{"error":"internal error","code":"INTERNAL"}`, string(pub.published[0].msg.Body))
	assert.Equal(t, 1, acker.acks)
	assert.Empty(t, acker.nacks)
	repo.AssertNumberOfCalls(t, "ErasePerson", 1)
}

func TestListener_HandleCommand_ShutdownDuringRetryLeavesDeliveryUnacked(t *testing.T) {
	h, repo, _ := setupHandlerWithMocks()
	mockPendingIndividual(repo)
	repo.On("ErasePerson", testifymock.Anything, "p1", testifymock.Anything).Return(nil, errors.New("connection reset"))
	acker := &fakeAcker{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	l := &Listener{retry: rabbitmq.RetryPolicy{MaxRetries: 3, Backoff: time.Hour}}
	l.handleCommand(ctx, &fakeReplyPublisher{}, h, finalizeDelivery(acker))

	assert.Zero(t, acker.acks)
	assert.Empty(t, acker.nacks, "the broker redelivers an unacknowledged message")
}

func TestListener_HandleEvent_RetryPolicy(t *testing.T) {
	body := []byte(`{"id":"c-1","partyId":"p1"}`)
	d := func(a amqp.Acknowledger) amqp.Delivery {
		return amqp.Delivery{Acknowledger: a, RoutingKey: EvtCustomerCreated, Body: body}
	}

	t.Run("transient error is retried then succeeds", func(t *testing.T) {
		h, repo, _ := setupHandlerWithMocks()
		repo.On("GetParty", testifymock.Anything, "p1").Return(nil, errors.New("connection reset")).Once()
		repo.On("GetParty", testifymock.Anything, "p1").Return(nil, domain.ErrNotFound) // party gone: acked
		acker := &fakeAcker{}

		fastRetry(3).handleEvent(context.Background(), h, d(acker))

		assert.Equal(t, 1, acker.acks)
		assert.Empty(t, acker.nacks)
		repo.AssertNumberOfCalls(t, "GetParty", 2)
	})

	t.Run("transient error is dead-lettered after the retries", func(t *testing.T) {
		h, repo, _ := setupHandlerWithMocks()
		repo.On("GetParty", testifymock.Anything, "p1").Return(nil, errors.New("connection reset"))
		acker := &fakeAcker{}

		fastRetry(1).handleEvent(context.Background(), h, d(acker))

		assert.Equal(t, []bool{false}, acker.nacks)
		repo.AssertNumberOfCalls(t, "GetParty", 2)
	})

	t.Run("malformed event is dead-lettered at once", func(t *testing.T) {
		h, _, _ := setupHandlerWithMocks()
		acker := &fakeAcker{}

		noRetryListener().handleEvent(noRetryContext(t), h, amqp.Delivery{Acknowledger: acker, RoutingKey: EvtCustomerCreated, Body: []byte(`{bad`)})

		assert.Equal(t, []bool{false}, acker.nacks, "nacked once, not left in a retry backoff")
	})

	t.Run("shutdown during retry leaves the event unacked", func(t *testing.T) {
		h, repo, _ := setupHandlerWithMocks()
		repo.On("GetParty", testifymock.Anything, "p1").Return(nil, errors.New("connection reset"))
		acker := &fakeAcker{}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		l := &Listener{retry: rabbitmq.RetryPolicy{MaxRetries: 3, Backoff: time.Hour}}

		l.handleEvent(ctx, h, d(acker))

		assert.Zero(t, acker.acks)
		assert.Empty(t, acker.nacks)
	})
}

func TestMarkPermanent(t *testing.T) {
	assert.NoError(t, markPermanent(nil))
	transient := errors.New("connection reset")
	assert.Same(t, transient, markPermanent(transient))
	assert.False(t, rabbitmq.IsPermanent(markPermanent(transient)))

	already := rabbitmq.Permanent(transient)
	assert.Equal(t, already, markPermanent(already))

	for _, err := range []error{
		domain.ErrNotFound, domain.ErrInvalidType, domain.ErrInvalidPayload, errMissingAuthorization,
	} {
		assert.True(t, rabbitmq.IsPermanent(markPermanent(err)), err.Error())
		assert.ErrorIs(t, markPermanent(err), err)
	}
}

func TestNewListener_UsesTheSharedRetryPolicy(t *testing.T) {
	l, err := NewListener(nil, false)
	require.NoError(t, err)
	assert.Equal(t, rabbitmq.DefaultRetryPolicy, l.retry)
}
