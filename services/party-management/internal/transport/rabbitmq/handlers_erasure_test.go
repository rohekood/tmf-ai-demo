package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"tmf/services/party-management/internal/domain"
)

var erasableByFinalize = []domain.PartyStatus{domain.PartyStatusDeletionPending, domain.PartyStatusDeleted}

func idBody(id string) amqp.Delivery {
	body, _ := json.Marshal(DeletePartyPayload{ID: id})
	return amqp.Delivery{Body: body}
}

func pendingParty(id string) *domain.Party {
	return &domain.Party{ID: id, Type: domain.PartyTypeIndividual, Status: string(domain.PartyStatusDeletionPending)}
}

// Finalising the deletion hard-erases the person in the transaction that writes evt.party.deleted:
// the erase runs first (it scrubs the outbox), the events after, under the canonical id.
func TestFinalizeDeletion_ErasesThePersonThenPublishesTheEvents(t *testing.T) {
	h, repo, pub := setupHandlerWithMocks()
	ctx := context.Background()
	const id = "0a1b2c3d-0000-4000-8000-abcdef012345"
	var order []string
	repo.On("GetParty", ctx, id).Return(pendingParty(id), nil)
	repo.On("ErasePerson", ctx, id, erasableByFinalize).Run(func(testifymock.Arguments) { order = append(order, "erase") }).Return(domain.ErasureResult{Found: true}, nil)
	pub.On("Publish", ctx, EventExchange, EvtPartyDeleted, map[string]any{"id": id}).Run(func(testifymock.Arguments) { order = append(order, "deleted") }).Return(nil)
	pub.On("Publish", ctx, EventExchange, EvtPartyStateChange, testifymock.Anything).Run(func(testifymock.Arguments) { order = append(order, "stateChange") }).Return(nil)

	require.NoError(t, h.HandleFinalizeDeletion(ctx, idBody(strings.ToUpper(id))), "an upper case id is the same person")

	assert.Equal(t, []string{"erase", "deleted", "stateChange"}, order)
	repo.AssertNotCalled(t, "UpdateIndividual", testifymock.Anything, testifymock.Anything)
	repo.AssertNotCalled(t, "UpdateOrganization", testifymock.Anything, testifymock.Anything)
}

// A party that an earlier release soft-deleted is erased by the same command, without a second
// evt.party.deleted (the first one went out then).
func TestFinalizeDeletion_ErasesASoftDeletedParty(t *testing.T) {
	h, repo, pub := setupHandlerWithMocks()
	ctx := context.Background()
	repo.On("GetParty", ctx, "p1").Return(&domain.Party{ID: "p1", Status: string(domain.PartyStatusDeleted)}, nil)
	repo.On("ErasePerson", ctx, "p1", erasableByFinalize).Return(domain.ErasureResult{Found: true}, nil)

	require.NoError(t, h.HandleFinalizeDeletion(ctx, idBody("p1")))

	repo.AssertNumberOfCalls(t, "ErasePerson", 1)
	pub.AssertNotCalled(t, "Publish", testifymock.Anything, testifymock.Anything, testifymock.Anything, testifymock.Anything)
}

func TestFinalizeDeletion_SkipsAPartyThatIsNotPending(t *testing.T) {
	h, repo, _ := setupHandlerWithMocks()
	ctx := context.Background()
	repo.On("GetParty", ctx, "p1").Return(&domain.Party{ID: "p1", Status: string(domain.PartyStatusActive)}, nil)

	require.NoError(t, h.HandleFinalizeDeletion(ctx, idBody("p1")))

	repo.AssertNotCalled(t, "ErasePerson", testifymock.Anything, testifymock.Anything, testifymock.Anything)
}

// The status is checked again under the lock of the erase: a party that went back to Active since is
// not erased and no event is sent.
func TestFinalizeDeletion_SkipsAPartyThatChangedStateMeanwhile(t *testing.T) {
	h, repo, pub := setupHandlerWithMocks()
	ctx := context.Background()
	repo.On("GetParty", ctx, "p1").Return(pendingParty("p1"), nil)
	repo.On("ErasePerson", ctx, "p1", erasableByFinalize).Return(nil, fmt.Errorf("db erase party failed: %w", domain.ErrNotErasable))

	require.NoError(t, h.HandleFinalizeDeletion(ctx, idBody("p1")))

	pub.AssertNotCalled(t, "Publish", testifymock.Anything, testifymock.Anything, testifymock.Anything, testifymock.Anything)
}

// A redelivery after the erase: the party is gone but the ledger knows it, so the erase confirms again
// and the command succeeds. A party that never existed keeps the not-found error of the lookup.
func TestFinalizeDeletion_RedeliveryAndGhost(t *testing.T) {
	t.Run("erased before", func(t *testing.T) {
		h, repo, pub := setupHandlerWithMocks()
		ctx := context.Background()
		repo.On("GetParty", ctx, "p1").Return(nil, domain.ErrNotFound)
		repo.On("ErasePerson", ctx, "p1", erasableByFinalize).Return(domain.ErasureResult{}, nil)

		require.NoError(t, h.HandleFinalizeDeletion(ctx, idBody("p1")))

		pub.AssertNotCalled(t, "Publish", testifymock.Anything, testifymock.Anything, testifymock.Anything, testifymock.Anything)
	})
	t.Run("never existed", func(t *testing.T) {
		h, repo, _ := setupHandlerWithMocks()
		ctx := context.Background()
		repo.On("GetParty", ctx, "p1").Return(nil, domain.ErrNotFound)
		repo.On("ErasePerson", ctx, "p1", erasableByFinalize).Return(nil, fmt.Errorf("db erase party failed: %w", domain.ErrNotFound))

		require.ErrorIs(t, h.HandleFinalizeDeletion(ctx, idBody("p1")), domain.ErrNotFound)
	})
	t.Run("the erase fails", func(t *testing.T) {
		h, repo, _ := setupHandlerWithMocks()
		ctx := context.Background()
		repo.On("GetParty", ctx, "p1").Return(nil, domain.ErrNotFound)
		repo.On("ErasePerson", ctx, "p1", erasableByFinalize).Return(nil, errors.New("connection reset"))

		require.EqualError(t, h.HandleFinalizeDeletion(ctx, idBody("p1")), "connection reset")
	})
}

// A late evt.customer.created of an erased person is acknowledged without touching anything.
func TestCustomerCreated_ForAnErasedPartyWritesNothing(t *testing.T) {
	h, repo, pub := setupHandlerWithMocks()
	ctx := context.Background()
	const id = "0a1b2c3d-0000-4000-8000-abcdef012345"
	repo.On("IsErased", ctx, id).Return(true, nil)

	body, _ := json.Marshal(map[string]string{"id": "c-1", "partyId": strings.ToUpper(id) + " "})
	require.NoError(t, h.HandleCustomerCreated(ctx, amqp.Delivery{Body: body}))

	repo.AssertNotCalled(t, "GetParty", testifymock.Anything, testifymock.Anything)
	repo.AssertNotCalled(t, "UpdateIndividual", testifymock.Anything, testifymock.Anything)
	pub.AssertNotCalled(t, "Publish", testifymock.Anything, testifymock.Anything, testifymock.Anything, testifymock.Anything)
}

// A failed ledger read is retried, never skipped.
func TestCustomerCreated_LedgerFailureIsRetried(t *testing.T) {
	h, repo, _ := setupHandlerWithMocks()
	ctx := context.Background()
	repo.On("IsErased", ctx, "p1").Return(false, errors.New("connection reset"))

	body, _ := json.Marshal(map[string]string{"id": "c-1", "partyId": "p1"})
	err := h.HandleCustomerCreated(ctx, amqp.Delivery{Body: body})

	require.ErrorContains(t, err, "connection reset")
	repo.AssertNotCalled(t, "GetParty", testifymock.Anything, testifymock.Anything)
}

// The manual purge goes through the same erase as the finalisation, is idempotent and confirms.
func TestPurge_GoesThroughTheErase(t *testing.T) {
	reply := func(t *testing.T, setup func(*MockRepository)) map[string]string {
		h, repo, pub := setupHandlerWithMocks()
		ctx := context.Background()
		setup(repo)
		var got any
		pub.On("Publish", ctx, "", "rq", testifymock.Anything).Run(func(a testifymock.Arguments) { got = a.Get(3) }).Return(nil)
		d := idBody("p1")
		d.ReplyTo = "rq"
		require.NoError(t, h.HandlePurgeParty(ctx, d))
		m, _ := got.(map[string]string)
		return m
	}
	deleted := &domain.Party{ID: "p1", Status: string(domain.PartyStatusDeleted)}
	purge := []domain.PartyStatus{domain.PartyStatusDeleted}

	t.Run("a soft-deleted party", func(t *testing.T) {
		got := reply(t, func(r *MockRepository) {
			r.On("GetParty", testifymock.Anything, "p1").Return(deleted, nil)
			r.On("ErasePerson", testifymock.Anything, "p1", purge).Return(domain.ErasureResult{Found: true}, nil)
		})
		assert.Equal(t, map[string]string{"status": "purged", "id": "p1"}, got)
	})
	t.Run("already erased: purged again", func(t *testing.T) {
		got := reply(t, func(r *MockRepository) {
			r.On("GetParty", testifymock.Anything, "p1").Return(nil, domain.ErrNotFound)
			r.On("ErasePerson", testifymock.Anything, "p1", purge).Return(domain.ErasureResult{}, nil)
		})
		assert.Equal(t, map[string]string{"status": "purged", "id": "p1"}, got)
	})
	t.Run("never existed", func(t *testing.T) {
		got := reply(t, func(r *MockRepository) {
			r.On("GetParty", testifymock.Anything, "p1").Return(nil, domain.ErrNotFound)
			r.On("ErasePerson", testifymock.Anything, "p1", purge).Return(nil, domain.ErrNotFound)
		})
		assert.Equal(t, map[string]string{"error": "party not found", "code": CodeNotFound}, got)
	})
	t.Run("changed state meanwhile", func(t *testing.T) {
		got := reply(t, func(r *MockRepository) {
			r.On("GetParty", testifymock.Anything, "p1").Return(deleted, nil)
			r.On("ErasePerson", testifymock.Anything, "p1", purge).Return(nil, domain.ErrNotErasable)
		})
		assert.Equal(t, map[string]string{"error": "party must be in Deleted status to be permanently removed"}, got)
	})
	t.Run("lookup fails", func(t *testing.T) {
		got := reply(t, func(r *MockRepository) {
			r.On("GetParty", testifymock.Anything, "p1").Return(nil, errors.New("connection reset"))
		})
		assert.Equal(t, map[string]string{"error": msgInternal, "code": CodeInternal}, got)
	})
}

// The start-up sweep erases every soft-deleted party, page by page, and survives one that fails.
func TestEraseDeletedParties(t *testing.T) {
	t.Run("pages and failures", func(t *testing.T) {
		h, repo, _ := setupHandlerWithMocks()
		ctx := context.Background()
		first := make([]string, sweepBatch)
		for i := range first {
			first[i] = fmt.Sprintf("p%03d", i)
		}
		repo.On("DeletedPartyIDs", ctx, "", sweepBatch).Return(first, nil)
		repo.On("DeletedPartyIDs", ctx, first[sweepBatch-1], sweepBatch).Return([]string{"q1", "q2"}, nil)
		repo.On("IsErased", ctx, testifymock.Anything).Return(false, nil)
		repo.On("ErasePerson", ctx, "q2", []domain.PartyStatus{domain.PartyStatusDeleted}).Return(nil, errors.New("boom"))
		repo.On("ErasePerson", ctx, testifymock.Anything, []domain.PartyStatus{domain.PartyStatusDeleted}).Return(domain.ErasureResult{Found: true}, nil)

		erased, failed, err := h.EraseDeletedParties(ctx)

		require.NoError(t, err)
		assert.Equal(t, sweepBatch+1, erased)
		assert.Equal(t, 1, failed)
	})
	t.Run("a party another replica erased first is skipped, not confirmed again", func(t *testing.T) {
		h, repo, _ := setupHandlerWithMocks()
		ctx := context.Background()
		repo.On("DeletedPartyIDs", ctx, "", sweepBatch).Return([]string{"won", "mine"}, nil)
		repo.On("IsErased", ctx, "won").Return(true, nil)
		repo.On("IsErased", ctx, "mine").Return(false, nil)
		repo.On("ErasePerson", ctx, "mine", []domain.PartyStatus{domain.PartyStatusDeleted}).Return(domain.ErasureResult{Found: true}, nil)

		erased, failed, err := h.EraseDeletedParties(ctx)

		require.NoError(t, err)
		assert.Equal(t, 1, erased)
		assert.Zero(t, failed)
		repo.AssertNotCalled(t, "ErasePerson", ctx, "won", testifymock.Anything)
	})
	t.Run("a failing ledger read counts as a failure and erases nothing", func(t *testing.T) {
		h, repo, _ := setupHandlerWithMocks()
		ctx := context.Background()
		repo.On("DeletedPartyIDs", ctx, "", sweepBatch).Return([]string{"x"}, nil)
		repo.On("IsErased", ctx, "x").Return(false, errors.New("ledger down"))

		erased, failed, err := h.EraseDeletedParties(ctx)

		require.NoError(t, err)
		assert.Zero(t, erased)
		assert.Equal(t, 1, failed)
		repo.AssertNotCalled(t, "ErasePerson", ctx, "x", testifymock.Anything)
	})
	t.Run("nothing to do", func(t *testing.T) {
		h, repo, _ := setupHandlerWithMocks()
		repo.On("DeletedPartyIDs", testifymock.Anything, "", sweepBatch).Return(nil, nil)
		erased, failed, err := h.EraseDeletedParties(context.Background())
		require.NoError(t, err)
		assert.Zero(t, erased+failed)
	})
	t.Run("listing fails", func(t *testing.T) {
		h, repo, _ := setupHandlerWithMocks()
		repo.On("DeletedPartyIDs", testifymock.Anything, "", sweepBatch).Return(nil, errors.New("down"))
		_, _, err := h.EraseDeletedParties(context.Background())
		require.EqualError(t, err, "down")
	})
}

// Every command reads and writes the party under its canonical id, whatever form it arrives in.
func TestHandlers_UseTheCanonicalPartyID(t *testing.T) {
	const id = "0a1b2c3d-0000-4000-8000-abcdef012345"
	forms := []string{strings.ToUpper(id), "{" + id + "}", " " + id + " "}
	for _, form := range forms {
		t.Run("get "+form, func(t *testing.T) {
			h, repo, pub := setupHandlerWithMocks()
			ctx := context.Background()
			repo.On("GetParty", ctx, id).Return(&domain.Party{ID: id, Type: domain.PartyTypeIndividual}, nil)
			repo.On("GetIndividual", ctx, id).Return(&domain.Individual{Party: domain.Party{ID: id}}, nil)
			pub.On("Publish", ctx, "", "rq", testifymock.Anything).Return(nil)
			d := idBody(form)
			d.ReplyTo = "rq"
			require.NoError(t, h.HandleGetParty(ctx, d))
			repo.AssertExpectations(t)
		})
		t.Run("delete "+form, func(t *testing.T) {
			h, repo, pub := setupHandlerWithMocks()
			ctx := context.Background()
			repo.On("GetParty", ctx, id).Return(&domain.Party{ID: id, Type: domain.PartyTypeIndividual, Status: "Active"}, nil)
			repo.On("GetIndividual", ctx, id).Return(&domain.Individual{Party: domain.Party{ID: id}}, nil)
			repo.On("UpdateIndividual", ctx, testifymock.Anything).Return(nil)
			pub.On("Publish", ctx, EventExchange, EvtPartyDeletionInitiated, map[string]any{"id": id, "type": domain.PartyTypeIndividual}).Return(nil)
			pub.On("Publish", ctx, EventExchange, EvtPartyStateChange, testifymock.Anything).Return(nil)
			require.NoError(t, h.HandleDeleteParty(ctx, idBody(form)))
			pub.AssertExpectations(t)
		})
	}
	t.Run("create stores the canonical ids", func(t *testing.T) {
		h, repo, pub := setupHandlerWithMocks()
		ctx := context.Background()
		pub.On("Publish", ctx, EventExchange, EvtPartyCreated, testifymock.Anything).Return(nil)
		var stored *domain.Individual
		repo.On("CreateIndividual", ctx, testifymock.Anything).Run(func(a testifymock.Arguments) { stored = a.Get(1).(*domain.Individual) }).Return(nil)
		repo.On("GetIndividual", ctx, id).Return(nil, domain.ErrNotFound)
		body, _ := json.Marshal(map[string]any{
			"@type": "Individual", "id": strings.ToUpper(id), "givenName": "A", "familyName": "B",
			"relatedParties": []map[string]any{{"relatedPartyId": "{" + strings.ToUpper(id) + "}", "role": "x"}},
		})
		require.NoError(t, h.HandleCreateParty(ctx, amqp.Delivery{Body: body}))
		require.NotNil(t, stored)
		assert.Equal(t, id, stored.ID)
		assert.Equal(t, id, stored.RelatedParties[0].RelatedPartyID)
	})
}

func TestClassifyError_ErasedPartyIsAConflict(t *testing.T) {
	for _, e := range []error{domain.ErrPartyErased, domain.ErrNotErasable} {
		code, msg := classifyError(fmt.Errorf("x: %w", e))
		assert.Equal(t, CodeConflict, code)
		assert.Equal(t, e.Error(), msg)
	}
}
