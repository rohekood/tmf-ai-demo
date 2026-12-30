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
			"name": "New", "status": domain.CustomerStatus("active"), "party_id": "party-9", "party_type": "",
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
		repo.On("GetCustomer", mock.Anything, "c-1").Return(&domain.Customer{ID: "c-1"}, nil).Once()
		repo.On("PatchCustomer", mock.Anything, "c-1", mock.Anything).Return(errors.New("boom"))
		err := h.HandleUpdateCustomer(context.Background(), amqp.Delivery{Body: body})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to update customer")
	})
	t.Run("fetch of the updated customer fails", func(t *testing.T) {
		h, repo, _, _ := newFlowHandlers()
		repo.On("PatchCustomer", mock.Anything, "c-1", mock.Anything).Return(nil)
		repo.On("GetCustomer", mock.Anything, "c-1").Return(&domain.Customer{ID: "c-1"}, nil).Once()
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

func TestHandleDeleteCustomer_RunsTheErasureAndReplies(t *testing.T) {
	h, _, pub, _ := newFlowHandlers()
	eraser := new(mockEraser)
	h.WithEraser(eraser)
	var actor string
	eraser.On("Record", mock.Anything, "c-1", mock.Anything).Run(func(a mock.Arguments) { actor = a.String(2) }).Return("req-1", nil)
	eraser.On("Process", mock.Anything, "req-1").Return(nil)
	pub.On("Publish", mock.Anything, "", "reply", map[string]string{"status": "deleted"}).Return(nil)

	err := h.HandleDeleteCustomer(context.Background(), amqp.Delivery{Body: []byte(`{"id":"c-1"}`), ReplyTo: "reply", Headers: amqp.Table{"user": "agent-7"}})

	require.NoError(t, err)
	assert.Equal(t, "agent-7", actor, "the requester is the acting user")
	pub.AssertExpectations(t)

	// Without a user the requester is the service itself.
	eraser.On("Record", mock.Anything, "c-2", "system.customer-management").Return("req-2", nil)
	eraser.On("Process", mock.Anything, "req-2").Return(nil)
	require.NoError(t, h.HandleDeleteCustomer(context.Background(), amqp.Delivery{Body: []byte(`{"id":"c-2"}`)}))
}

func TestHandleDeleteCustomer_FailsWhenTheErasureFails(t *testing.T) {
	h, _, pub, _ := newFlowHandlers()
	eraser := new(mockEraser)
	h.WithEraser(eraser)

	eraser.On("Record", mock.Anything, "missing", mock.Anything).Return("", domain.ErrNotFound)
	assert.ErrorIs(t, h.HandleDeleteCustomer(context.Background(), amqp.Delivery{Body: []byte(`{"id":"missing"}`)}), domain.ErrNotFound)

	eraser.On("Record", mock.Anything, "c-1", mock.Anything).Return("req-1", nil)
	eraser.On("Process", mock.Anything, "req-1").Return(errors.New("journal unreachable"))
	err := h.HandleDeleteCustomer(context.Background(), amqp.Delivery{Body: []byte(`{"id":"c-1"}`), ReplyTo: "reply"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to delete customer")
	pub.AssertNotCalled(t, "Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestErasureFailsClosedWhenNoEraserIsWired(t *testing.T) {
	h, repo, _, _ := newFlowHandlers()
	repo.On("SearchCustomers", mock.Anything, mock.Anything).Return([]domain.Customer{{ID: "c-1"}}, nil)

	err := h.HandleDeleteCustomer(context.Background(), amqp.Delivery{Body: []byte(`{"id":"c-1"}`)})
	assert.ErrorIs(t, err, errErasureUnavailable, "a delete that skipped the journal must never run")

	err = h.HandlePartyEvent(context.Background(), amqp.Delivery{RoutingKey: EvtPartyDeleted, Body: []byte(`{"id":"p-1"}`)})
	assert.ErrorIs(t, err, errErasureUnavailable)

	assert.ErrorIs(t, unavailableEraser{}.Process(context.Background(), "r"), errErasureUnavailable)
}

func TestPartyDeletedErasesEveryCustomerOfTheParty(t *testing.T) {
	h, repo, _, _ := newFlowHandlers()
	eraser := new(mockEraser)
	h.WithEraser(eraser)
	repo.On("SearchCustomers", mock.Anything, map[string]any{"party_id": "p-1"}).Return([]domain.Customer{{ID: "c-1"}, {ID: "c-2"}, {ID: "c-gone"}, {ID: "c-stuck"}}, nil)
	eraser.On("Record", mock.Anything, "c-1", "system.customer-management").Return("r-1", nil)
	eraser.On("Record", mock.Anything, "c-2", "system.customer-management").Return("r-2", nil)
	eraser.On("Record", mock.Anything, "c-gone", mock.Anything).Return("", domain.ErrNotFound) // erased meanwhile
	eraser.On("Record", mock.Anything, "c-stuck", mock.Anything).Return("r-stuck", nil)
	eraser.On("Process", mock.Anything, "r-1").Return(nil)
	eraser.On("Process", mock.Anything, "r-2").Return(nil)
	eraser.On("Process", mock.Anything, "r-stuck").Return(errors.New("journal unreachable"))

	err := h.HandlePartyEvent(context.Background(), amqp.Delivery{RoutingKey: EvtPartyDeleted, Body: []byte(`{"id":"p-1"}`)})

	require.NoError(t, err, "a customer that fails now is finished by the erasure worker: the event is not retried for it")
	eraser.AssertNumberOfCalls(t, "Process", 3)
	repo.AssertNotCalled(t, "PatchCustomer", mock.Anything, mock.Anything, mock.Anything)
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
