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

type guardCase struct {
	name     string
	from, to string
	want     error
}

var guardCases = []guardCase{
	{"deleted to active", "Deleted", "Active", domain.ErrStatusTransition},
	{"pending to active", "DeletionPending", "Active", domain.ErrStatusTransition},
	{"pending to deleted", "DeletionPending", "Deleted", domain.ErrStatusTransition},
	{"active to pending", "Active", "DeletionPending", domain.ErrStatusTransition},
	{"initialized to deleted", "Initialized", "Deleted", domain.ErrStatusTransition},
	{"unknown value", "Active", "Suspended", domain.ErrInvalidStatus},
}

// A rejected status leaves the party untouched and writes no event: the mocks have no UpdateX or
// Publish expectation, so a call would panic, and AssertNotCalled names it.
func assertNothingWritten(t *testing.T, repo *MockRepository, pub *mockTestPublisher) {
	t.Helper()
	repo.AssertNotCalled(t, "UpdateIndividual", testifymock.Anything, testifymock.Anything)
	repo.AssertNotCalled(t, "UpdateOrganization", testifymock.Anything, testifymock.Anything)
	pub.AssertNotCalled(t, "Publish", testifymock.Anything, testifymock.Anything, testifymock.Anything, testifymock.Anything)
}

func TestHandleUpdateParty_StatusGuard(t *testing.T) {
	for _, partyType := range []domain.PartyType{domain.PartyTypeIndividual, domain.PartyTypeOrganization} {
		for _, c := range guardCases {
			t.Run(string(partyType)+" "+c.name, func(t *testing.T) {
				h, repo, pub := setupHandlerWithMocks()
				ctx := context.Background()
				repo.On("GetParty", ctx, "g-1").Return(&domain.Party{ID: "g-1", Type: partyType, Status: c.from}, nil)

				body, _ := json.Marshal(map[string]any{
					"@type": string(partyType), "id": "g-1", "givenName": "N", "tradingName": "N", "status": c.to,
				})
				err := h.HandleUpdateParty(ctx, amqp.Delivery{Body: body})

				assert.ErrorIs(t, err, c.want)
				assertNothingWritten(t, repo, pub)
			})
		}
	}
}

func TestHandleUpdateParty_StatusGuardAllowsUnchangedAndOrdinary(t *testing.T) {
	for _, c := range []guardCase{
		{"pending stays pending", "DeletionPending", "DeletionPending", nil},
		{"pending without status", "DeletionPending", "", nil},
		{"initialized to active", "Initialized", "Active", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, repo, pub := setupHandlerWithMocks()
			ctx := context.Background()
			repo.On("GetParty", ctx, "g-2").Return(&domain.Party{ID: "g-2", Type: domain.PartyTypeIndividual, Status: c.from}, nil)
			repo.On("UpdateIndividual", ctx, testifymock.MatchedBy(func(i *domain.Individual) bool {
				return i.Status == firstNonEmpty(c.to, c.from)
			})).Return(nil)
			pub.On("Publish", ctx, EventExchange, testifymock.Anything, testifymock.Anything).Return(nil)
			pub.On("Publish", ctx, "", testifymock.Anything, testifymock.Anything).Return(nil)

			body, _ := json.Marshal(map[string]any{"@type": "Individual", "id": "g-2", "givenName": "N", "status": c.to})
			require.NoError(t, h.HandleUpdateParty(ctx, amqp.Delivery{Body: body}))
			repo.AssertCalled(t, "UpdateIndividual", ctx, testifymock.Anything)
		})
	}
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func TestHandlePatchParty_StatusGuard(t *testing.T) {
	for _, partyType := range []domain.PartyType{domain.PartyTypeIndividual, domain.PartyTypeOrganization} {
		for _, c := range guardCases {
			t.Run(string(partyType)+" "+c.name, func(t *testing.T) {
				h, repo, pub := setupHandlerWithMocks()
				ctx := context.Background()
				party := domain.Party{ID: "g-3", Type: partyType, Status: c.from}
				repo.On("GetParty", ctx, "g-3").Return(&party, nil)
				repo.On("GetIndividual", ctx, "g-3").Return(&domain.Individual{Party: party}, nil)
				repo.On("GetOrganization", ctx, "g-3").Return(&domain.Organization{Party: party}, nil)

				st := c.to
				body, _ := json.Marshal(PatchPartyPayload{ID: "g-3", Status: &st})
				err := h.HandlePatchParty(ctx, amqp.Delivery{Body: body})

				assert.ErrorIs(t, err, c.want)
				assertNothingWritten(t, repo, pub)
			})
		}
	}
}

// A patch of other fields of a DeletionPending party, or one that repeats its status, still works.
func TestHandlePatchParty_StatusGuardAllowsUnchanged(t *testing.T) {
	for _, partyType := range []domain.PartyType{domain.PartyTypeIndividual, domain.PartyTypeOrganization} {
		for _, withStatus := range []bool{false, true} {
			t.Run(string(partyType), func(t *testing.T) {
				h, repo, pub := setupHandlerWithMocks()
				ctx := context.Background()
				party := domain.Party{ID: "g-4", Type: partyType, Status: "DeletionPending"}
				repo.On("GetParty", ctx, "g-4").Return(&party, nil)
				repo.On("GetIndividual", ctx, "g-4").Return(&domain.Individual{Party: party}, nil)
				repo.On("GetOrganization", ctx, "g-4").Return(&domain.Organization{Party: party}, nil)
				repo.On("UpdateIndividual", ctx, testifymock.Anything).Return(nil)
				repo.On("UpdateOrganization", ctx, testifymock.Anything).Return(nil)
				pub.On("Publish", ctx, EventExchange, EvtPartyUpdated, testifymock.Anything).Return(nil)
				pub.On("Publish", ctx, "", testifymock.Anything, testifymock.Anything).Return(nil)

				name := "Renamed"
				payload := PatchPartyPayload{ID: "g-4", GivenName: &name}
				if withStatus {
					st := "DeletionPending"
					payload.Status = &st
				}
				body, _ := json.Marshal(payload)
				require.NoError(t, h.HandlePatchParty(ctx, amqp.Delivery{Body: body}))
				pub.AssertNotCalled(t, "Publish", ctx, EventExchange, EvtPartyStateChange, testifymock.Anything)
			})
		}
	}
}
