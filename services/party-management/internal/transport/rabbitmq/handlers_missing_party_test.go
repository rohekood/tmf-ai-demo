package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/party-management/internal/domain"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// A party whose base row exists but whose individual/organization row is missing (or whose read
// fails) must produce an error, never a nil dereference. A missing row is marked
// rabbitmq.Permanent (retrying cannot create it) and a database error is returned unmarked; the
// party listener does not act on the marker yet, so this only pins the classification. No status
// update and no event may happen on either path.

type partyHandlerCall func(h *Handlers, ctx context.Context, partyID string) error

func deletionPartyCalls() map[string]partyHandlerCall {
	return map[string]partyHandlerCall{
		"finalize": func(h *Handlers, ctx context.Context, id string) error {
			body, _ := json.Marshal(DeletePartyPayload{ID: id})
			return h.HandleFinalizeDeletion(ctx, amqp.Delivery{Body: body})
		},
		"cancel": func(h *Handlers, ctx context.Context, id string) error {
			body, _ := json.Marshal(DeletePartyPayload{ID: id})
			return h.HandleCancelDeletion(ctx, amqp.Delivery{Body: body})
		},
		"customer-created-race": func(h *Handlers, ctx context.Context, id string) error {
			body, _ := json.Marshal(map[string]string{"id": "c", "partyId": id})
			return h.HandleCustomerCreated(ctx, amqp.Delivery{Body: body})
		},
	}
}

func TestDeletionHandlers_MissingOrFailingSubresource(t *testing.T) {
	dbErr := errors.New("connection reset")
	for name, call := range deletionPartyCalls() {
		for _, ptype := range []domain.PartyType{domain.PartyTypeIndividual, domain.PartyTypeOrganization} {
			for _, tc := range []struct {
				label     string
				err       error
				permanent bool
			}{
				{"not found", domain.ErrNotFound, true},
				{"db error", dbErr, false},
			} {
				t.Run(name+"/"+string(ptype)+"/"+tc.label, func(t *testing.T) {
					h, repo, _ := setupHandlerWithMocks()
					ctx := context.Background()
					repo.On("GetParty", ctx, "p1").Return(&domain.Party{
						ID: "p1", Type: ptype, Status: string(domain.PartyStatusDeletionPending),
					}, nil)
					if ptype == domain.PartyTypeIndividual {
						repo.On("GetIndividual", ctx, "p1").Return(nil, tc.err)
					} else {
						repo.On("GetOrganization", ctx, "p1").Return(nil, tc.err)
					}

					var err error
					require.NotPanics(t, func() { err = call(h, ctx, "p1") })
					require.Error(t, err)
					assert.ErrorIs(t, err, tc.err)
					assert.Equal(t, tc.permanent, rabbitmq.IsPermanent(err))
					repo.AssertNotCalled(t, "UpdateIndividual", testifymock.Anything, testifymock.Anything)
					repo.AssertNotCalled(t, "UpdateOrganization", testifymock.Anything, testifymock.Anything)
				})
			}
		}
	}
}

func TestDeletionHandlers_MissingParty(t *testing.T) {
	for name, call := range deletionPartyCalls() {
		t.Run(name+"/not found", func(t *testing.T) {
			h, repo, _ := setupHandlerWithMocks()
			ctx := context.Background()
			repo.On("GetParty", ctx, "gone").Return(nil, domain.ErrNotFound)
			err := call(h, ctx, "gone")
			if name == "customer-created-race" {
				// The party is gone, so there is no deletion to abort: ack.
				assert.NoError(t, err)
			} else {
				assert.ErrorIs(t, err, domain.ErrNotFound)
			}
		})
	}
}

func TestHandleCustomerCreated_PartyDBErrorFailsForRetry(t *testing.T) {
	h, repo, _ := setupHandlerWithMocks()
	ctx := context.Background()
	repo.On("GetParty", ctx, "p-db").Return(nil, errors.New("connection reset"))
	err := deletionPartyCalls()["customer-created-race"](h, ctx, "p-db")
	require.Error(t, err)
	assert.False(t, rabbitmq.IsPermanent(err))
}

func TestHandleGetParty_SubresourceError(t *testing.T) {
	for _, ptype := range []domain.PartyType{domain.PartyTypeIndividual, domain.PartyTypeOrganization} {
		t.Run(string(ptype), func(t *testing.T) {
			h, repo, pub := setupHandlerWithMocks()
			ctx := context.Background()
			repo.On("GetParty", ctx, "p1").Return(&domain.Party{ID: "p1", Type: ptype}, nil)
			if ptype == domain.PartyTypeIndividual {
				repo.On("GetIndividual", ctx, "p1").Return(nil, domain.ErrNotFound)
			} else {
				repo.On("GetOrganization", ctx, "p1").Return(nil, domain.ErrNotFound)
			}
			pub.On("Publish", ctx, "", "reply", testifymock.MatchedBy(func(b any) bool {
				m, ok := b.(map[string]string)
				return ok && m["error"] != ""
			})).Return(nil)
			body, _ := json.Marshal(map[string]string{"id": "p1"})
			require.NoError(t, h.HandleGetParty(ctx, amqp.Delivery{Body: body, ReplyTo: "reply"}))
			pub.AssertExpectations(t)
		})
	}
}
