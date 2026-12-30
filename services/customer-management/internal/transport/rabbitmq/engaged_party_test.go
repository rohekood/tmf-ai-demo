package rabbitmq

import (
	"context"
	"errors"
	"testing"

	"tmf/services/customer-management/internal/domain"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestResolveEngagedParty(t *testing.T) {
	ep := func(id, typ string) *EngagedPartyDTO { return &EngagedPartyDTO{ID: id, ReferredType: typ} }
	tests := []struct {
		name         string
		ep           *EngagedPartyDTO
		flatID       string
		flatType     string
		wantID       string
		wantType     string
		wantErr      error
		wantErrMatch bool
	}{
		{name: "nothing", wantErrMatch: false},
		{name: "flat fields", flatID: "p1", flatType: "Individual", wantID: "p1", wantType: "Individual"},
		{name: "engagedParty", ep: ep("p1", "Organization"), wantID: "p1", wantType: "Organization"},
		{name: "engagedParty without type", ep: ep("p1", ""), wantID: "p1"},
		{name: "engagedParty without type keeps the flat type", ep: ep("p1", ""), flatType: "Individual", wantID: "p1", wantType: "Individual"},
		{name: "both agree", ep: ep("p1", "Individual"), flatID: "p1", flatType: "Individual", wantID: "p1", wantType: "Individual"},
		{name: "engagedParty without id", ep: ep("", "Individual"), wantErr: domain.ErrInvalidPayload},
		{name: "id conflict", ep: ep("p1", "Individual"), flatID: "p2", wantErr: domain.ErrInvalidPayload},
		{name: "type conflict", ep: ep("p1", "Individual"), flatType: "Organization", wantErr: domain.ErrInvalidPayload},
		{name: "bad referred type", ep: ep("p1", "Person"), wantErr: domain.ErrInvalidReferredType},
		{name: "bad flat type", flatID: "p1", flatType: "individual", wantErr: domain.ErrInvalidReferredType},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, typ, err := resolveEngagedParty(tt.ep, tt.flatID, tt.flatType)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantID, id)
			assert.Equal(t, tt.wantType, typ)
		})
	}
}

func TestReconcilePartyType(t *testing.T) {
	got, err := reconcilePartyType("", "", "")
	require.NoError(t, err)
	assert.Equal(t, "", got)
	got, _ = reconcilePartyType("", "Organization", "")
	assert.Equal(t, "Organization", got)
	got, _ = reconcilePartyType("", "", "Individual")
	assert.Equal(t, "Individual", got)
	got, err = reconcilePartyType("Individual", "Individual", "Individual")
	require.NoError(t, err)
	assert.Equal(t, "Individual", got)
	_, err = reconcilePartyType("Individual", "Organization", "")
	assert.ErrorIs(t, err, domain.ErrPartyTypeMismatch)
	_, err = reconcilePartyType("Individual", "", "Organization")
	assert.ErrorIs(t, err, domain.ErrPartyTypeMismatch)
	_, err = reconcilePartyType("", "Individual", "Organization")
	assert.ErrorIs(t, err, domain.ErrPartyTypeMismatch)
}

func TestClassifyError_EngagedParty(t *testing.T) {
	code, msg := classifyError(domain.ErrInvalidReferredType)
	assert.Equal(t, CodeInvalidInput, code)
	assert.Equal(t, domain.ErrInvalidReferredType.Error(), msg)
	code, msg = classifyError(errors.Join(domain.ErrPartyTypeMismatch))
	assert.Equal(t, CodeInvalidInput, code)
	assert.Equal(t, domain.ErrPartyTypeMismatch.Error(), msg)
}

func onboard(t *testing.T, checker *mockPartyChecker, body string) (created *domain.Customer, reply map[string]string) {
	t.Helper()
	h, repo, pub, evt := newFlowHandlers()
	if checker != nil {
		h.WithPartyChecker(checker)
	}
	repo.On("CreateCustomer", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		created = args.Get(1).(*domain.Customer)
	}).Return(nil).Maybe()
	repo.On("GetCustomer", mock.Anything, mock.Anything).Return(nil, domain.ErrNotFound).Maybe()
	evt.On("Publish", mock.Anything, EvtCustomerCreated, mock.Anything).Return(nil).Maybe()
	pub.On("Publish", mock.Anything, "", "reply", mock.Anything).Run(func(args mock.Arguments) {
		if m, ok := args.Get(3).(map[string]string); ok {
			reply = m
		}
	}).Return(nil).Maybe()
	require.NoError(t, h.HandleOnboardCustomer(context.Background(), amqp.Delivery{Body: []byte(body), ReplyTo: "reply"}))
	return created, reply
}

func TestHandleOnboardCustomer_EngagedParty(t *testing.T) {
	t.Run("engagedParty is stored as party id and type", func(t *testing.T) {
		c, _ := onboard(t, nil, `{"id":"c1","name":"N","engagedParty":{"id":"p1","@referredType":"Organization","href":"/x"}}`)
		require.NotNil(t, c)
		assert.Equal(t, "p1", c.PartyID)
		assert.Equal(t, "Organization", c.PartyType)
	})
	t.Run("an unknown referred type is rejected", func(t *testing.T) {
		c, reply := onboard(t, nil, `{"id":"c1","name":"N","engagedParty":{"id":"p1","@referredType":"Person"}}`)
		assert.Nil(t, c)
		assert.Equal(t, CodeInvalidInput, reply["code"])
		assert.Equal(t, domain.ErrInvalidReferredType.Error(), reply["error"])
	})
	t.Run("the flat partyType is validated too", func(t *testing.T) {
		c, reply := onboard(t, nil, `{"id":"c1","name":"N","partyId":"p1","partyType":"company"}`)
		assert.Nil(t, c)
		assert.Equal(t, CodeInvalidInput, reply["code"])
	})
	t.Run("a type that differs from the party's is rejected", func(t *testing.T) {
		c, reply := onboard(t, &mockPartyChecker{partyType: "Individual"}, `{"id":"c1","name":"N","engagedParty":{"id":"p1","@referredType":"Organization"}}`)
		assert.Nil(t, c)
		assert.Equal(t, domain.ErrPartyTypeMismatch.Error(), reply["error"])
	})
	t.Run("a missing type is taken from the party", func(t *testing.T) {
		c, _ := onboard(t, &mockPartyChecker{partyType: "Organization"}, `{"id":"c1","name":"N","engagedParty":{"id":"p1"}}`)
		require.NotNil(t, c)
		assert.Equal(t, "Organization", c.PartyType)
	})
}

// replyBox records the last error-envelope reply a handler published.
type replyBox struct{ m map[string]string }

func patchHandlers(t *testing.T, checker *mockPartyChecker, existing *domain.Customer) (*Handlers, *MockRepository, *mockEventPublisher, *replyBox) {
	t.Helper()
	h, repo, pub, evt := newFlowHandlers()
	if checker != nil {
		h.WithPartyChecker(checker)
	}
	repo.On("GetCustomer", mock.Anything, "c-1").Return(existing, nil)
	box := &replyBox{}
	pub.On("Publish", mock.Anything, "", "reply", mock.Anything).Run(func(args mock.Arguments) {
		if m, ok := args.Get(3).(map[string]string); ok {
			box.m = m
		}
	}).Return(nil).Maybe()
	return h, repo, evt, box
}

func TestHandleUpdateCustomer_Repoint(t *testing.T) {
	update := func(h *Handlers, body string) error {
		return h.HandleUpdateCustomer(context.Background(), amqp.Delivery{Body: []byte(body), ReplyTo: "reply"})
	}
	t.Run("re-point to a new party stores id and type together and publishes evt.customer.updated", func(t *testing.T) {
		h, repo, evt, _ := patchHandlers(t, &mockPartyChecker{partyType: "Organization"}, &domain.Customer{ID: "c-1", PartyID: "p-old", PartyType: "Individual"})
		repo.On("PatchCustomer", mock.Anything, "c-1", map[string]any{"party_id": "p-new", "party_type": "Organization"}).Return(nil)
		evt.On("Publish", mock.Anything, EvtCustomerUpdated, mock.Anything).Return(nil).Once()
		require.NoError(t, update(h, `{"id":"c-1","engagedParty":{"id":"p-new","@referredType":"Organization"}}`))
		repo.AssertExpectations(t)
		evt.AssertExpectations(t)
	})
	t.Run("a flat partyId alone takes the type from the party", func(t *testing.T) {
		h, repo, evt, _ := patchHandlers(t, &mockPartyChecker{partyType: "Organization"}, &domain.Customer{ID: "c-1", PartyID: "p-old", PartyType: "Individual"})
		repo.On("PatchCustomer", mock.Anything, "c-1", map[string]any{"party_id": "p-new", "party_type": "Organization"}).Return(nil)
		evt.On("Publish", mock.Anything, EvtCustomerUpdated, mock.Anything).Return(nil)
		require.NoError(t, update(h, `{"id":"c-1","partyId":"p-new"}`))
		repo.AssertExpectations(t)
	})
	t.Run("the same party id cannot change type", func(t *testing.T) {
		h, repo, _, box := patchHandlers(t, nil, &domain.Customer{ID: "c-1", PartyID: "p1", PartyType: "Individual"})
		require.NoError(t, update(h, `{"id":"c-1","engagedParty":{"id":"p1","@referredType":"Organization"}}`))
		assert.Equal(t, CodeInvalidInput, box.m["code"])
		assert.Equal(t, domain.ErrPartyTypeMismatch.Error(), box.m["error"])
		repo.AssertNotCalled(t, "PatchCustomer", mock.Anything, mock.Anything, mock.Anything)
	})
	t.Run("the type must match the new party's", func(t *testing.T) {
		h, _, _, box := patchHandlers(t, &mockPartyChecker{partyType: "Individual"}, &domain.Customer{ID: "c-1", PartyID: "p-old", PartyType: "Individual"})
		require.NoError(t, update(h, `{"id":"c-1","engagedParty":{"id":"p-new","@referredType":"Organization"}}`))
		assert.Equal(t, CodeInvalidInput, box.m["code"])
		assert.Equal(t, domain.ErrPartyTypeMismatch.Error(), box.m["error"])
	})
	t.Run("a deleted party cannot be re-pointed to", func(t *testing.T) {
		h, _, _, box := patchHandlers(t, &mockPartyChecker{err: domain.ErrPartyDeleted}, &domain.Customer{ID: "c-1"})
		require.NoError(t, update(h, `{"id":"c-1","partyId":"p-new"}`))
		assert.Equal(t, CodeInvalidInput, box.m["code"])
		assert.Equal(t, domain.ErrPartyDeleted.Error(), box.m["error"])
	})
	t.Run("an unknown party cannot be re-pointed to", func(t *testing.T) {
		h, _, _, box := patchHandlers(t, &mockPartyChecker{err: domain.ErrPartyNotFound}, &domain.Customer{ID: "c-1"})
		require.NoError(t, update(h, `{"id":"c-1","partyId":"p-new"}`))
		assert.Equal(t, CodeInvalidInput, box.m["code"])
	})
	t.Run("Party Management being down is the same INTERNAL reply create gives", func(t *testing.T) {
		h, _, _, box := patchHandlers(t, &mockPartyChecker{err: errors.New("connection refused")}, &domain.Customer{ID: "c-1"})
		require.NoError(t, update(h, `{"id":"c-1","partyId":"p-new"}`))
		assert.Equal(t, CodeInternal, box.m["code"])
		assert.Equal(t, msgInternal, box.m["error"])
	})
	t.Run("an unknown referred type is rejected", func(t *testing.T) {
		h, _, _, box := patchHandlers(t, nil, &domain.Customer{ID: "c-1"})
		require.NoError(t, update(h, `{"id":"c-1","engagedParty":{"id":"p","@referredType":"Person"}}`))
		assert.Equal(t, CodeInvalidInput, box.m["code"])
		assert.Equal(t, domain.ErrInvalidReferredType.Error(), box.m["error"])
	})
	t.Run("engagedParty conflicting with the flat fields is rejected", func(t *testing.T) {
		h, _, _, box := patchHandlers(t, nil, &domain.Customer{ID: "c-1"})
		require.NoError(t, update(h, `{"id":"c-1","engagedParty":{"id":"p1"},"partyId":"p2"}`))
		assert.Equal(t, CodeInvalidInput, box.m["code"])
		assert.Equal(t, msgInvalidPayload, box.m["error"])
	})
	t.Run("a type without a party id is rejected", func(t *testing.T) {
		h, _, _, box := patchHandlers(t, nil, &domain.Customer{ID: "c-1"})
		require.NoError(t, update(h, `{"id":"c-1","partyType":"Organization"}`))
		assert.Equal(t, CodeInvalidInput, box.m["code"])
		assert.Equal(t, msgInvalidPayload, box.m["error"])
	})
	t.Run("an unknown customer is NOT_FOUND", func(t *testing.T) {
		h, _, pub, _ := newFlowHandlers2()
		var reply map[string]string
		pub.On("Publish", mock.Anything, "", "reply", mock.Anything).Run(func(args mock.Arguments) {
			reply, _ = args.Get(3).(map[string]string)
		}).Return(nil)
		require.NoError(t, update(h, `{"id":"c-1","partyId":"p"}`))
		assert.Equal(t, CodeNotFound, reply["code"])
	})
	t.Run("without a reply queue a rejected update is dropped, not dead-lettered", func(t *testing.T) {
		h, _, _, _ := patchHandlers(t, nil, &domain.Customer{ID: "c-1"})
		require.NoError(t, h.HandleUpdateCustomer(context.Background(), amqp.Delivery{Body: []byte(`{"id":"c-1","engagedParty":{"id":"p","@referredType":"Person"}}`)}))
	})
}

func newFlowHandlers2() (*Handlers, *MockRepository, *MockPublisher, *mockEventPublisher) {
	h, repo, pub, evt := newFlowHandlers()
	repo.On("GetCustomer", mock.Anything, "c-1").Return(nil, domain.ErrNotFound)
	return h, repo, pub, evt
}
