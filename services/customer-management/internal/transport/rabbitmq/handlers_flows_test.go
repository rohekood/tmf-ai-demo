package rabbitmq

import (
	"context"
	"errors"
	"testing"
	"tmf/services/customer-management/internal/domain"

	"github.com/jackc/pgx/v5/pgconn"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func newFlowHandlers() (*Handlers, *MockRepository, *MockPublisher, *mockEventPublisher) {
	repo := new(MockRepository)
	pub := new(MockPublisher)
	evt := new(mockEventPublisher)
	return NewHandlers(repo, pub, &mockTransactionManager{}, evt), repo, pub, evt
}

func TestHandleOnboardCustomer_GeneratesIDWhenMissing(t *testing.T) {
	h, repo, _, evt := newFlowHandlers()
	var created *domain.Customer
	repo.On("CreateCustomer", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		created = args.Get(1).(*domain.Customer)
	}).Return(nil)
	repo.On("GetCustomer", mock.Anything, mock.Anything).Return(nil, domain.ErrNotFound).Maybe()
	evt.On("Publish", mock.Anything, EvtCustomerCreated, mock.Anything).Return(nil)

	err := h.HandleOnboardCustomer(context.Background(), amqp.Delivery{Body: []byte(`{"name":"No Id"}`)})

	require.NoError(t, err)
	require.NotNil(t, created)
	assert.NotEmpty(t, created.ID, "a customer onboarded without an id gets a generated one")
	assert.Equal(t, "No Id", created.Name)
}

func TestHandleOnboardCustomer_EventPublishFailureFailsTheCommand(t *testing.T) {
	h, repo, _, evt := newFlowHandlers()
	repo.On("CreateCustomer", mock.Anything, mock.Anything).Return(nil)
	repo.On("GetCustomer", mock.Anything, mock.Anything).Return(nil, domain.ErrNotFound).Maybe()
	evt.On("Publish", mock.Anything, EvtCustomerCreated, mock.Anything).Return(errors.New("outbox down"))

	err := h.HandleOnboardCustomer(context.Background(), amqp.Delivery{Body: []byte(`{"id":"c-1","name":"x"}`)})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to publish event")
}

func TestHandleUpdateCustomer_Flows(t *testing.T) {
	body := []byte(`{"id":"c-1","name":"New","status":"active","partyId":"party-9"}`)
	t.Run("patches scalar fields including party id, publishes and replies", func(t *testing.T) {
		h, repo, pub, evt := newFlowHandlers()
		repo.On("PatchCustomer", mock.Anything, "c-1", map[string]any{
			"name": "New", "status": domain.CustomerStatus("active"), "party_id": "party-9",
		}).Return(nil)
		repo.On("GetCustomer", mock.Anything, "c-1").Return(&domain.Customer{ID: "c-1"}, nil)
		evt.On("Publish", mock.Anything, EvtCustomerUpdated, mock.Anything).Return(nil)
		pub.On("Publish", mock.Anything, "", "reply", map[string]string{"status": "updated"}).Return(nil)

		require.NoError(t, h.HandleUpdateCustomer(context.Background(), amqp.Delivery{Body: body, ReplyTo: "reply"}))
		repo.AssertExpectations(t)
		pub.AssertExpectations(t)
	})
	// The backfill of Pricing's replica re-saves each customer unchanged and relies on
	// evt.customer.updated being published whether or not a value differs from the stored one.
	t.Run("an update that changes nothing still publishes evt.customer.updated", func(t *testing.T) {
		h, repo, pub, evt := newFlowHandlers()
		repo.On("PatchCustomer", mock.Anything, "c-1", map[string]any{"name": "Same"}).Return(nil)
		repo.On("GetCustomer", mock.Anything, "c-1").Return(&domain.Customer{ID: "c-1", Name: "Same"}, nil)
		evt.On("Publish", mock.Anything, EvtCustomerUpdated, &domain.Customer{ID: "c-1", Name: "Same"}).Return(nil).Once()
		pub.On("Publish", mock.Anything, "", "reply", map[string]string{"status": "updated"}).Return(nil)

		require.NoError(t, h.HandleUpdateCustomer(context.Background(), amqp.Delivery{Body: []byte(`{"id":"c-1","name":"Same"}`), ReplyTo: "reply"}))
		evt.AssertExpectations(t)
	})
	t.Run("patch failure", func(t *testing.T) {
		h, repo, _, _ := newFlowHandlers()
		repo.On("PatchCustomer", mock.Anything, "c-1", mock.Anything).Return(errors.New("boom"))
		err := h.HandleUpdateCustomer(context.Background(), amqp.Delivery{Body: body})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to update customer")
	})
	t.Run("fetch of the updated customer fails", func(t *testing.T) {
		h, repo, _, _ := newFlowHandlers()
		repo.On("PatchCustomer", mock.Anything, "c-1", mock.Anything).Return(nil)
		repo.On("GetCustomer", mock.Anything, "c-1").Return(nil, errors.New("gone"))
		err := h.HandleUpdateCustomer(context.Background(), amqp.Delivery{Body: body})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to fetch updated customer")
	})
	t.Run("event publish fails", func(t *testing.T) {
		h, repo, _, evt := newFlowHandlers()
		repo.On("PatchCustomer", mock.Anything, "c-1", mock.Anything).Return(nil)
		repo.On("GetCustomer", mock.Anything, "c-1").Return(&domain.Customer{ID: "c-1"}, nil)
		evt.On("Publish", mock.Anything, EvtCustomerUpdated, mock.Anything).Return(errors.New("outbox"))
		err := h.HandleUpdateCustomer(context.Background(), amqp.Delivery{Body: body})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to publish event")
	})
}

func TestHandleSearchCustomer_FireAndForgetDoesNotReply(t *testing.T) {
	h, repo, pub, _ := newFlowHandlers()
	repo.On("SearchCustomers", mock.Anything, map[string]any{"name": "x"}).Return([]domain.Customer{}, nil)

	require.NoError(t, h.HandleSearchCustomer(context.Background(), amqp.Delivery{Body: []byte(`{"name":"x"}`)}))
	pub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestHandleDeleteCustomer_EventPublishFailure(t *testing.T) {
	h, repo, _, evt := newFlowHandlers()
	repo.On("DeleteCustomer", mock.Anything, "c-1").Return(nil)
	evt.On("Publish", mock.Anything, EvtCustomerDeleted, mock.Anything).Return(errors.New("outbox"))

	err := h.HandleDeleteCustomer(context.Background(), amqp.Delivery{Body: []byte(`{"id":"c-1"}`)})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to publish delete event")
}

func TestHandleLogInteraction_UsesProvidedInteractionDate(t *testing.T) {
	h, repo, _, _ := newFlowHandlers()
	var got *domain.CustomerInteraction
	repo.On("AddInteraction", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		got = args.Get(1).(*domain.CustomerInteraction)
	}).Return(nil)

	body := []byte(`{"id":"i-1","customerId":"c-1","interactionDate":"2024-05-06T07:08:09Z"}`)
	require.NoError(t, h.HandleLogInteraction(context.Background(), amqp.Delivery{Body: body}))

	require.NotNil(t, got)
	assert.Equal(t, "2024-05-06T07:08:09Z", got.InteractionDate.Format("2006-01-02T15:04:05Z07:00"))
}

func TestHandlePartyEvent_UnknownRoutingKeyIsIgnored(t *testing.T) {
	h, repo, pub, _ := newFlowHandlers()
	err := h.HandlePartyEvent(context.Background(), amqp.Delivery{RoutingKey: "evt.party.other", Body: []byte(`{"id":"p-1"}`)})
	require.NoError(t, err)
	repo.AssertNotCalled(t, "SearchCustomers", mock.Anything, mock.Anything)
	pub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestHandlePartyDeletionInitiated_Decisions(t *testing.T) {
	ctx := context.Background()
	cmd := map[string]string{"id": "p-1"}

	t.Run("empty id is ignored", func(t *testing.T) {
		h, repo, pub, _ := newFlowHandlers()
		require.NoError(t, h.handlePartyDeletionInitiated(ctx, PartyEventPayload{}))
		repo.AssertNotCalled(t, "SearchCustomers", mock.Anything, mock.Anything)
		pub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})
	t.Run("active customer blocks the deletion", func(t *testing.T) {
		h, repo, pub, _ := newFlowHandlers()
		repo.On("SearchCustomers", mock.Anything, mock.Anything).Return([]domain.Customer{{ID: "c", Status: domain.CustomerStatusActive}}, nil)
		pub.On("Publish", mock.Anything, "tmf.party", CmdPartyCancelDeletion, cmd).Return(nil)
		require.NoError(t, h.handlePartyDeletionInitiated(ctx, PartyEventPayload{ID: "p-1"}))
		pub.AssertExpectations(t)
	})
	t.Run("only closed or suspended customers approve the deletion", func(t *testing.T) {
		h, repo, pub, _ := newFlowHandlers()
		repo.On("SearchCustomers", mock.Anything, mock.Anything).Return([]domain.Customer{
			{ID: "c1", Status: domain.CustomerStatusClosed}, {ID: "c2", Status: domain.CustomerStatusSuspended},
		}, nil)
		pub.On("Publish", mock.Anything, "tmf.party", CmdPartyFinalizeDeletion, cmd).Return(nil)
		require.NoError(t, h.handlePartyDeletionInitiated(ctx, PartyEventPayload{ID: "p-1"}))
		pub.AssertExpectations(t)
	})
	t.Run("cancel publish failure is returned", func(t *testing.T) {
		h, repo, pub, _ := newFlowHandlers()
		repo.On("SearchCustomers", mock.Anything, mock.Anything).Return([]domain.Customer{{Status: domain.CustomerStatusActive}}, nil)
		pub.On("Publish", mock.Anything, "tmf.party", CmdPartyCancelDeletion, cmd).Return(errors.New("down"))
		err := h.handlePartyDeletionInitiated(ctx, PartyEventPayload{ID: "p-1"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to publish cancel command")
	})
	t.Run("finalize publish failure is returned", func(t *testing.T) {
		h, repo, pub, _ := newFlowHandlers()
		repo.On("SearchCustomers", mock.Anything, mock.Anything).Return([]domain.Customer{}, nil)
		pub.On("Publish", mock.Anything, "tmf.party", CmdPartyFinalizeDeletion, cmd).Return(errors.New("down"))
		err := h.handlePartyDeletionInitiated(ctx, PartyEventPayload{ID: "p-1"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to publish finalize command")
	})
}

// GAP-012: the party outbox no longer stores the user's bearer token, so a party event reaches
// customer-management with the user's identity but no Authorization header. The event consumer
// must still act on it (here: approve a party deletion by sending the finalize command).
func TestPartyEventHandler_DoesNotRequireABearerToken(t *testing.T) {
	h, repo, pub, _ := newFlowHandlers()
	repo.On("SearchCustomers", mock.Anything, mock.Anything).Return([]domain.Customer{}, nil)
	pub.On("Publish", mock.Anything, "tmf.party", CmdPartyFinalizeDeletion, map[string]string{"id": "p-1"}).Return(nil)

	err := partyEventHandler(h)(context.Background(), amqp.Delivery{
		RoutingKey: EvtPartyDeletionInitiated,
		Headers:    amqp.Table{"user": "u-1"},
		Body:       []byte(`{"id":"p-1"}`),
	})

	require.NoError(t, err)
	pub.AssertExpectations(t)
}

func TestHandleOnboardCustomer_DuplicateDerivedIDWithoutStoredRowFailsTheCommand(t *testing.T) {
	h, repo, _, _ := newFlowHandlers()
	dup := &pgconn.PgError{Code: pgUniqueViolation}
	repo.On("CreateCustomer", mock.Anything, mock.Anything).Return(dup)
	repo.On("GetCustomer", mock.Anything, mock.Anything).Return(nil, domain.ErrNotFound)

	err := h.HandleOnboardCustomer(context.Background(), amqp.Delivery{Body: []byte(`{"name":"x"}`), CorrelationId: "corr"})

	require.ErrorIs(t, err, dup, "a unique violation that is not a redelivery of this create stays a failure")
}

func TestHandleLogInteraction_DuplicateDerivedIDIsAcknowledged(t *testing.T) {
	h, repo, pub, _ := newFlowHandlers()
	repo.On("AddInteraction", mock.Anything, mock.Anything).Return(&pgconn.PgError{Code: pgUniqueViolation})
	pub.On("Publish", mock.Anything, "", "reply", mock.MatchedBy(func(m map[string]string) bool {
		return m["status"] == "logged" && m["id"] != ""
	})).Return(nil)

	err := h.HandleLogInteraction(context.Background(), amqp.Delivery{Body: []byte(`{"customerId":"c-1"}`), ReplyTo: "reply", CorrelationId: "corr"})

	require.NoError(t, err)
	pub.AssertExpectations(t)
}
