package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"tmf/services/party-management/internal/domain"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestHandleCreateParty_PayloadTypeMismatch(t *testing.T) {
	tests := []struct {
		name    string
		partyTy string
		wantErr string
	}{
		{"individual", "Individual", "failed to unmarshal Individual payload"},
		{"organization", "Organization", "failed to unmarshal Organization payload"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _, _ := setupHandlerWithMocks()
			// "@type" parses, but contactMediums has the wrong JSON type for the DTO.
			body := []byte(`{"@type":"` + tt.partyTy + `","id":"x","contactMediums":"nope"}`)

			err := h.HandleCreateParty(context.Background(), amqp.Delivery{Body: body})

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestHandleCreateParty_OrganizationGeneratesID(t *testing.T) {
	h, repo, pub := setupHandlerWithMocks()
	ctx := context.Background()
	var created *domain.Organization
	repo.On("CreateOrganization", ctx, testifymock.Anything).Run(func(args testifymock.Arguments) {
		created = args.Get(1).(*domain.Organization)
	}).Return(nil)
	repo.On("GetOrganization", testifymock.Anything, testifymock.Anything).Return(nil, domain.ErrNotFound).Maybe()
	pub.On("Publish", ctx, testifymock.Anything, testifymock.Anything, testifymock.Anything).Return(nil)

	err := h.HandleCreateParty(ctx, amqp.Delivery{Body: []byte(`{"@type":"Organization","tradingName":"Acme"}`)})

	require.NoError(t, err)
	require.NotNil(t, created)
	assert.NotEmpty(t, created.ID, "a missing id is generated")
	assert.Equal(t, domain.PartyTypeOrganization, created.Type)
	assert.Equal(t, "Acme", created.TradingName)
}

func TestHandleUpdateParty_PayloadTypeMismatch(t *testing.T) {
	tests := []struct {
		name    string
		partyTy string
		wantErr string
	}{
		{"individual", "Individual", "failed to unmarshal Update payload"},
		{"organization", "Organization", "failed to unmarshal Organization update payload"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h, _, _ := setupHandlerWithMocks()
			body := []byte(`{"@type":"` + tt.partyTy + `","id":"x","contactMediums":"nope"}`)

			err := h.HandleUpdateParty(context.Background(), amqp.Delivery{Body: body})

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// A non-string status is tolerated (logged) and processing goes on: the failure
// then comes from the repository lookup, not from the status.
func TestHandleUpdateParty_MalformedStatusIsTolerated(t *testing.T) {
	for _, partyTy := range []string{"Individual", "Organization"} {
		t.Run(partyTy, func(t *testing.T) {
			h, repo, _ := setupHandlerWithMocks()
			ctx := context.Background()
			repo.On("GetParty", ctx, "p-1").Return(nil, domain.ErrNotFound)

			body := []byte(`{"@type":"` + partyTy + `","id":"p-1","status":42}`)
			err := h.HandleUpdateParty(ctx, amqp.Delivery{Body: body})

			assert.ErrorIs(t, err, domain.ErrNotFound)
			repo.AssertCalled(t, "GetParty", ctx, "p-1")
		})
	}
}

func TestHandleSearchParty_EmailAndStatusCriteria(t *testing.T) {
	h, repo, _ := setupHandlerWithMocks()
	ctx := context.Background()
	repo.On("SearchParties", ctx, map[string]any{"email": "a@b.c", "status": "Active"}).
		Return([]domain.Party{}, nil)

	email, status := "a@b.c", "Active"
	body, _ := json.Marshal(SearchPartyPayload{Email: &email, Status: &status})

	require.NoError(t, h.HandleSearchParty(ctx, amqp.Delivery{Body: body}))
	repo.AssertExpectations(t)
}

func TestHandlePurgeParty_DeleteError(t *testing.T) {
	h, repo, pub := setupHandlerWithMocks()
	ctx := context.Background()
	repo.On("GetParty", ctx, "p-1").Return(&domain.Party{ID: "p-1", Status: string(domain.PartyStatusDeleted)}, nil)
	repo.On("ErasePerson", ctx, "p-1", testifymock.Anything).Return(nil, errors.New("fk violation"))
	var reply any
	pub.On("Publish", ctx, "", "reply", testifymock.Anything).Run(func(args testifymock.Arguments) {
		reply = args.Get(3)
	}).Return(nil)

	body, _ := json.Marshal(DeletePartyPayload{ID: "p-1"})
	err := h.HandlePurgeParty(ctx, amqp.Delivery{Body: body, ReplyTo: "reply"})

	require.NoError(t, err)
	assert.Equal(t, map[string]string{"error": "internal error", "code": "INTERNAL"}, reply, "raw error text must not reach the caller")
}
