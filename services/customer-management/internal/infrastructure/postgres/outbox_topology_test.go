package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/pkg/rabbitmq/topologytest"
)

// The outbox relay publishes to EventsExchange, and the broker is provisioned from
// scripts/rabbitmq/definitions.json alone. Every customer event must therefore reach the queues of
// all its consumers from that exchange: party-management's race guard (party.events, which binds
// tmf.events), pricing's tier replica (q.pricing.customer.sync, tmf.events) and account-payment
// (q.account.payment, customer.events). Before the exchange-to-exchange binding customer.events ->
// tmf.events existed, only the last one received evt.customer.created.
func TestEventsExchange_CustomerEventsReachEveryConsumer(t *testing.T) {
	assert.Equal(t, "customer.events", EventsExchange)

	created := topologytest.Routes(t, EventsExchange, "evt.customer.created")
	assert.Contains(t, created, "party.events")
	assert.Contains(t, created, "q.pricing.customer.sync")
	assert.Contains(t, created, "q.account.payment")

	// Pricing's tier replica also consumes evt.customer.updated.
	assert.Contains(t, topologytest.Routes(t, EventsExchange, "evt.customer.updated"), "q.pricing.customer.sync")

	// Only evt.customer.# is forwarded: a key outside it reaches nothing, in particular not the
	// customer.events queue that consumes party events from tmf.events (no loop).
	assert.Empty(t, topologytest.Routes(t, EventsExchange, "evt.party.updated"))
}

// The command that starts a person's deletion after the erasure of their last customer is relayed
// to customer.events like every outbox row; the broker must carry it on to party-management's
// command queue (customer.events -> tmf.party -> party.commands) and nowhere else.
func TestEventsExchange_PartyDeletionCommandReachesPartyManagementOnly(t *testing.T) {
	assert.Equal(t, []string{"party.commands"}, topologytest.Routes(t, EventsExchange, "cmd.party.initiate_deletion"))
}
