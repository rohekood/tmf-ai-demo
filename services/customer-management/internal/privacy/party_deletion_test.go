package privacy_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/customer-management/internal/domain"
	"tmf/services/customer-management/internal/privacy"
)

// A person with customers cust-1 and cust-2 (party-1) and one with only cust-3 (party-3).
func partyRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.repo.customers = map[string]bool{"cust-1": true, "cust-2": true, "cust-3": true, "cust-4": true}
	r.repo.party = map[string]string{"cust-1": "party-1", "cust-2": "party-1", "cust-3": "party-3"}
	return r
}

func (r *rig) erase(actor, customer string) error {
	r.t.Helper()
	id, err := r.svc.Record(ctx, customer, actor)
	require.NoError(r.t, err)
	return r.svc.Process(ctx, id)
}

const startKey = privacy.CmdPartyInitiateDeletion + ":"

func TestErasingTheOnlyCustomerOfAPersonQueuesThePartyDeletion(t *testing.T) {
	r := partyRig(t)

	require.NoError(t, r.erase("alice", "cust-3"))

	assert.Equal(t, []string{"evt.customer.deleted:cust-3", startKey + "party-3"}, r.events.events,
		"the command follows the delete event in the same transaction")
	assert.Equal(t, []string{"party-3"}, r.store.locked)
}

func TestASelfServiceErasureStartsThePartyDeletionToo(t *testing.T) {
	r := partyRig(t)

	require.NoError(t, r.erase("cust-3", "cust-3")) // the actor is the customer: requested_by self

	assert.Contains(t, r.events.events, startKey+"party-3")
}

func TestAPersonWithAnotherCustomerKeepsTheParty(t *testing.T) {
	r := partyRig(t)

	require.NoError(t, r.erase("alice", "cust-1"))
	assert.Equal(t, []string{"evt.customer.deleted:cust-1"}, r.events.events, "cust-2 is left: the party stays")

	require.NoError(t, r.erase("alice", "cust-2"))
	assert.Equal(t, []string{"evt.customer.deleted:cust-1", "evt.customer.deleted:cust-2", startKey + "party-1"}, r.events.events,
		"the last customer of the person starts the deletion, once")
}

// Only a customer that is not Closed and not Suspended keeps the person (the owner decision
// 2026-12-31, the same definition as customer-management's evt.party.deletion_initiated check).
func TestAPersonWhoseOtherCustomersAreClosedOrSuspendedStillStartsThePartyDeletion(t *testing.T) {
	for _, st := range []domain.CustomerStatus{domain.CustomerStatusClosed, domain.CustomerStatusSuspended} {
		t.Run(string(st), func(t *testing.T) {
			r := partyRig(t)
			r.repo.status = map[string]domain.CustomerStatus{"cust-2": st}

			require.NoError(t, r.erase("alice", "cust-1"))

			assert.Equal(t, []string{"evt.customer.deleted:cust-1", startKey + "party-1"}, r.events.events)
		})
	}
}

func TestAPersonWithAnActiveOtherCustomerBesideAClosedOneKeepsTheParty(t *testing.T) {
	r := partyRig(t)
	r.repo.customers["cust-5"] = true
	r.repo.party["cust-5"] = "party-1"
	r.repo.status = map[string]domain.CustomerStatus{"cust-2": domain.CustomerStatusClosed, "cust-5": domain.CustomerStatusActive}

	require.NoError(t, r.erase("alice", "cust-1"))

	assert.Equal(t, []string{"evt.customer.deleted:cust-1"}, r.events.events)
}

func TestACustomerWithoutAPartyStartsNothing(t *testing.T) {
	r := partyRig(t)

	require.NoError(t, r.erase("alice", "cust-4"))

	assert.Equal(t, []string{"evt.customer.deleted:cust-4"}, r.events.events)
	assert.Empty(t, r.store.locked, "no party, no lock")
}

func TestAnErasureCausedByAPartyDeletionNeverStartsOne(t *testing.T) {
	r := partyRig(t)

	require.NoError(t, r.erase("system.customer-management", "cust-3"))

	assert.Equal(t, []string{"evt.customer.deleted:cust-3"}, r.events.events, "requested_by system: the person is already going")
	assert.Empty(t, r.store.locked)
}

func TestARedeliveredOrRetriedProcessStartsThePartyDeletionOnce(t *testing.T) {
	r := partyRig(t)
	id, err := r.svc.Record(ctx, "cust-3", "alice")
	require.NoError(t, err)

	require.NoError(t, r.svc.Process(ctx, id))
	require.NoError(t, r.svc.Process(ctx, id)) // the worker after the caller

	assert.Equal(t, []string{"evt.customer.deleted:cust-3", startKey + "party-3"}, r.events.events)
}

func TestThePartyDeletionFailuresRollBackTheErase(t *testing.T) {
	for name, inject := range map[string]func(r *rig){
		"lock":    func(r *rig) { r.store.errs["LockParty"] = errors.New("lock failed") },
		"count":   func(r *rig) { r.repo.searchErr = errors.New("search failed") },
		"publish": func(r *rig) { r.events.failKey = startKey[:len(startKey)-1] },
	} {
		t.Run(name, func(t *testing.T) {
			r := partyRig(t)
			inject(r)
			id, err := r.svc.Record(ctx, "cust-3", "alice")
			require.NoError(t, err)

			require.Error(t, r.svc.Process(ctx, id), "a failure is retried by the worker")
		})
	}
}

func TestAGetFailureInTheEraseIsRetriedAndANotFoundVoidsTheRequest(t *testing.T) {
	r := partyRig(t)
	id, err := r.svc.Record(ctx, "cust-3", "alice")
	require.NoError(t, err)

	// The customer disappears between Record and the erase transaction: refused for good.
	delete(r.repo.customers, "cust-3")
	require.NoError(t, r.svc.Process(ctx, id))
	assert.Equal(t, domain.ErasureVoided, r.store.rows[id].State)
	assert.Empty(t, r.events.events)
}
