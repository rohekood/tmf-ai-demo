package rabbitmq

import (
	"context"
	"encoding/json"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"tmf/services/party-management/internal/domain"
)

func userIs(want string) any {
	return testifymock.MatchedBy(func(ctx context.Context) bool {
		got, _ := ctx.Value(domain.UserContextKey).(string)
		return got == want
	})
}

// cmd.party.initiate_deletion (sent by customer-management after the erasure of a person's last
// customer) starts the same saga as cmd.party.delete, but runs without the RPC pre-check: it carries no
// token, and the saga's own check (evt.party.deletion_initiated) refuses a person with an active customer.
func TestHandleInitiateDeletion_StartsTheSagaWithoutThePreCheckAsTheSendingService(t *testing.T) {
	h, repo, pub := setupHandlerWithMocks()
	h.WithCustomerChecker(&mockCustomerChecker{err: assert.AnError}) // would fail the delete closed
	ctx := context.Background()
	repo.On("GetParty", userIs("system.customer-management"), "p-1").Return(&domain.Party{
		ID: "p-1", Type: domain.PartyTypeIndividual, Status: string(domain.PartyStatusActive),
	}, nil)
	repo.On("GetIndividual", userIs("system.customer-management"), "p-1").Return(&domain.Individual{Party: domain.Party{ID: "p-1"}}, nil)
	repo.On("UpdateIndividual", userIs("system.customer-management"), testifymock.MatchedBy(func(i *domain.Individual) bool {
		return i.Status == string(domain.PartyStatusDeletionPending)
	})).Return(nil)
	pub.On("Publish", testifymock.Anything, EventExchange, EvtPartyDeletionInitiated, testifymock.Anything).Return(nil)
	pub.On("Publish", testifymock.Anything, EventExchange, EvtPartyStateChange, testifymock.Anything).Return(nil)

	body, _ := json.Marshal(DeletePartyPayload{ID: "p-1"})
	require.NoError(t, h.HandleInitiateDeletion(ctx, amqp.Delivery{Body: body}))

	repo.AssertCalled(t, "UpdateIndividual", testifymock.Anything, testifymock.Anything)
	pub.AssertCalled(t, "Publish", testifymock.Anything, EventExchange, EvtPartyDeletionInitiated, testifymock.Anything)
}

func TestHandleInitiateDeletion_KeepsTheUserOfTheCommandWhenThereIsOne(t *testing.T) {
	h, repo, _ := setupHandlerWithMocks()
	repo.On("GetParty", userIs("u-9"), "p-2").Return(&domain.Party{
		ID: "p-2", Type: domain.PartyTypeIndividual, Status: string(domain.PartyStatusDeletionPending),
	}, nil)

	body, _ := json.Marshal(DeletePartyPayload{ID: "p-2"})
	require.NoError(t, h.HandleInitiateDeletion(context.Background(), amqp.Delivery{Body: body, Headers: amqp.Table{"user": "u-9"}}),
		"a party already pending is a success")
	repo.AssertNotCalled(t, "UpdateIndividual", testifymock.Anything, testifymock.Anything)
}

// A person already Deleted or DeletionPending is a no-op: no update, no event, no error.
func TestHandleInitiateDeletion_ADeletedOrPendingPartyIsANoOp(t *testing.T) {
	for _, st := range []domain.PartyStatus{domain.PartyStatusDeleted, domain.PartyStatusDeletionPending} {
		t.Run(string(st), func(t *testing.T) {
			h, repo, pub := setupHandlerWithMocks()
			repo.On("GetParty", testifymock.Anything, "p-5").Return(&domain.Party{
				ID: "p-5", Type: domain.PartyTypeIndividual, Status: string(st),
			}, nil)

			body, _ := json.Marshal(DeletePartyPayload{ID: "p-5"})
			require.NoError(t, h.HandleInitiateDeletion(context.Background(), amqp.Delivery{Body: body}))

			repo.AssertNotCalled(t, "UpdateIndividual", testifymock.Anything, testifymock.Anything)
			pub.AssertNotCalled(t, "Publish", testifymock.Anything, testifymock.Anything, testifymock.Anything, testifymock.Anything)
		})
	}
}

// A person who is already gone (a second command, or the party deleted meanwhile) is nothing to start:
// a success, not an error that would be retried and dead-lettered. cmd.party.delete still reports it.
func TestHandleInitiateDeletion_APartyThatIsGoneIsASuccess(t *testing.T) {
	h, repo, _ := setupHandlerWithMocks()
	repo.On("GetParty", testifymock.Anything, "p-3").Return((*domain.Party)(nil), domain.ErrNotFound)

	body, _ := json.Marshal(DeletePartyPayload{ID: "p-3"})
	require.NoError(t, h.HandleInitiateDeletion(context.Background(), amqp.Delivery{Body: body}))
	assert.ErrorIs(t, h.HandleDeleteParty(context.Background(), amqp.Delivery{Body: body}), domain.ErrNotFound)
}

func TestHandleInitiateDeletion_AFailureOtherThanNotFoundIsReturned(t *testing.T) {
	h, repo, _ := setupHandlerWithMocks()
	repo.On("GetParty", testifymock.Anything, "p-4").Return((*domain.Party)(nil), assert.AnError)

	body, _ := json.Marshal(DeletePartyPayload{ID: "p-4"})
	assert.ErrorIs(t, h.HandleInitiateDeletion(context.Background(), amqp.Delivery{Body: body}), assert.AnError)
}

func TestListener_GetHandler_InitiateDeletion(t *testing.T) {
	handler, ok := (&Listener{}).GetHandler(CmdPartyInitiateDeletion, &Handlers{})
	assert.True(t, ok)
	assert.NotNil(t, handler)
	assert.Equal(t, "cmd.party.initiate_deletion", CmdPartyInitiateDeletion)
}
