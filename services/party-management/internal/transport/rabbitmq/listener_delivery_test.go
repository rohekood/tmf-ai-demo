package rabbitmq

import (
	"context"
	"errors"
	"sync"
	"testing"

	"tmf/services/party-management/internal/domain"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// fakeAcker records how a delivery was settled; err makes every settle call fail.
type fakeAcker struct {
	mu    sync.Mutex
	acks  int
	nacks []bool // requeue flag of each nack
	err   error
}

func (f *fakeAcker) Ack(uint64, bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acks++
	return f.err
}

func (f *fakeAcker) Nack(_ uint64, _ bool, requeue bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nacks = append(f.nacks, requeue)
	return f.err
}

func (f *fakeAcker) Reject(uint64, bool) error { return f.err }

type publishedReply struct {
	key string
	msg amqp.Publishing
}

type fakeReplyPublisher struct {
	published []publishedReply
	err       error
}

func (f *fakeReplyPublisher) PublishWithContext(_ context.Context, _, key string, _, _ bool, msg amqp.Publishing) error {
	f.published = append(f.published, publishedReply{key: key, msg: msg})
	return f.err
}

func authedHeaders() amqp.Table {
	return amqp.Table{"user": "u-1", "Authorization": "Bearer t"}
}

func TestListener_HandleEvent(t *testing.T) {
	tests := []struct {
		name      string
		key       string
		body      string
		ackErr    error
		wantAcks  int
		wantNacks int
	}{
		{"customer created without party is acked", EvtCustomerCreated, `{"id":"c-1"}`, nil, 1, 0},
		{"malformed customer event is nacked without requeue", EvtCustomerCreated, `{bad`, nil, 0, 1},
		{"unknown event is ignored and acked", "evt.other", `{}`, nil, 1, 0},
		{"ack failure is tolerated", EvtCustomerCreated, `{"id":"c-1"}`, errors.New("channel closed"), 1, 0},
		{"nack failure is tolerated", EvtCustomerCreated, `{bad`, errors.New("channel closed"), 0, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _, _ := setupHandlerWithMocks()
			acker := &fakeAcker{err: tt.ackErr}
			d := amqp.Delivery{Acknowledger: acker, RoutingKey: tt.key, Body: []byte(tt.body)}

			(&Listener{}).handleEvent(context.Background(), h, d)

			assert.Equal(t, tt.wantAcks, acker.acks)
			assert.Len(t, acker.nacks, tt.wantNacks)
			for _, requeue := range acker.nacks {
				assert.False(t, requeue, "failed events must dead-letter, not requeue")
			}
		})
	}
}

func TestListener_HandleCommand_UnknownRoutingKeyIsNacked(t *testing.T) {
	for _, ackErr := range []error{nil, errors.New("channel closed")} {
		h, _, _ := setupHandlerWithMocks()
		acker := &fakeAcker{err: ackErr}
		pub := &fakeReplyPublisher{}

		(&Listener{}).handleCommand(context.Background(), pub, h,
			amqp.Delivery{Acknowledger: acker, RoutingKey: "unknown.command", Headers: authedHeaders()})

		assert.Equal(t, []bool{false}, acker.nacks)
		assert.Zero(t, acker.acks)
		assert.Empty(t, pub.published)
	}
}

func TestListener_HandleCommand_Success(t *testing.T) {
	for _, ackErr := range []error{nil, errors.New("channel closed")} {
		h, repo, _ := setupHandlerWithMocks()
		repo.On("SearchParties", testifymock.Anything, testifymock.Anything).Return([]domain.Party{}, nil)
		acker := &fakeAcker{err: ackErr}
		pub := &fakeReplyPublisher{}

		(&Listener{}).handleCommand(context.Background(), pub, h, amqp.Delivery{
			Acknowledger: acker, RoutingKey: QueryPartySearch, Headers: authedHeaders(), Body: []byte(`{}`),
		})

		assert.Equal(t, 1, acker.acks)
		assert.Empty(t, acker.nacks)
		assert.Empty(t, pub.published, "a successful handler replies itself, not the listener")
		repo.AssertCalled(t, "SearchParties", testifymock.Anything, testifymock.Anything)
	}
}

func TestListener_HandleCommand_ErrorWithoutReplyToIsNacked(t *testing.T) {
	for _, ackErr := range []error{nil, errors.New("channel closed")} {
		h, _, _ := setupHandlerWithMocks()
		acker := &fakeAcker{err: ackErr}
		pub := &fakeReplyPublisher{}

		// No Authorization header: the JWT middleware rejects the message.
		(&Listener{}).handleCommand(context.Background(), pub, h,
			amqp.Delivery{Acknowledger: acker, RoutingKey: QueryPartySearch, Body: []byte(`{}`)})

		assert.Equal(t, []bool{false}, acker.nacks, "no requeue so the broker dead-letters it")
		assert.Zero(t, acker.acks)
		assert.Empty(t, pub.published)
	}
}

func TestListener_HandleCommand_ErrorWithReplyToAnswersCaller(t *testing.T) {
	h, _, _ := setupHandlerWithMocks()
	acker := &fakeAcker{}
	pub := &fakeReplyPublisher{}

	(&Listener{}).handleCommand(context.Background(), pub, h, amqp.Delivery{
		Acknowledger:  acker,
		RoutingKey:    QueryPartySearch,
		Headers:       amqp.Table{"user": "u-1"}, // Authorization missing
		Body:          []byte(`{}`),
		ReplyTo:       "reply.q",
		CorrelationId: "corr-9",
	})

	require.Len(t, pub.published, 1)
	got := pub.published[0]
	assert.Equal(t, "reply.q", got.key)
	assert.Equal(t, "corr-9", got.msg.CorrelationId)
	assert.Equal(t, "u-1", got.msg.Headers["user"])
	assert.Equal(t, "application/json", got.msg.ContentType)
	assert.JSONEq(t, `{"error":"missing Authorization header"}`, string(got.msg.Body))
	assert.Equal(t, 1, acker.acks, "an answered RPC is acked, not dead-lettered")
	assert.Empty(t, acker.nacks)
}

func TestListener_HandleCommand_ReplyFailuresAreTolerated(t *testing.T) {
	h, _, _ := setupHandlerWithMocks()
	acker := &fakeAcker{err: errors.New("channel closed")}
	pub := &fakeReplyPublisher{err: errors.New("publish failed")}

	(&Listener{}).handleCommand(context.Background(), pub, h, amqp.Delivery{
		Acknowledger: acker, RoutingKey: QueryPartySearch, Body: []byte(`{}`), ReplyTo: "reply.q",
	})

	assert.Len(t, pub.published, 1, "publish was attempted")
	assert.Equal(t, 1, acker.acks, "ack was still attempted after the failed publish")
}

func TestListener_GetHandler_Purge(t *testing.T) {
	handler, valid := (&Listener{}).GetHandler(CmdPartyPurge, &Handlers{})
	assert.True(t, valid)
	assert.NotNil(t, handler)
}

// GAP-012: the outbox no longer stores the user's bearer token, so the saga commands that
// customer-management sends in reaction to a party event (finalize/cancel deletion) arrive with
// identity headers but no Authorization. They must still be handled; user commands still need one.
func TestListener_HandleCommand_SagaCommandsDoNotRequireABearerToken(t *testing.T) {
	for _, key := range []string{CmdPartyFinalizeDeletion, CmdPartyCancelDeletion} {
		t.Run(key, func(t *testing.T) {
			h, repo, _ := setupHandlerWithMocks()
			repo.On("GetParty", testifymock.Anything, "p-1").Return(&domain.Party{
				ID: "p-1", Type: domain.PartyTypeIndividual, Status: "Active",
			}, nil)
			acker := &fakeAcker{}

			(&Listener{}).handleCommand(context.Background(), &fakeReplyPublisher{}, h, amqp.Delivery{
				Acknowledger: acker, RoutingKey: key, Headers: amqp.Table{"user": "u-1"}, Body: []byte(`{"id":"p-1"}`),
			})

			assert.Equal(t, 1, acker.acks)
			assert.Empty(t, acker.nacks)
			repo.AssertCalled(t, "GetParty", testifymock.Anything, "p-1")
		})
	}
}

func TestBearerRequired(t *testing.T) {
	assert.False(t, bearerRequired(CmdPartyFinalizeDeletion))
	assert.False(t, bearerRequired(CmdPartyCancelDeletion))
	assert.False(t, bearerRequired(CmdPartyInitiateDeletion))
	for _, key := range []string{CmdPartyCreate, CmdPartyUpdate, CmdPartyPatch, CmdPartyDelete, CmdPartyPurge, QueryPartyGet, QueryPartySearch} {
		assert.True(t, bearerRequired(key), key)
	}
}
