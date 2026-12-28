package rabbitmq

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The queues each service consumes are checked against scripts/rabbitmq/definitions.json (DLX
// argument, durability, DLQ and bindings) by the service's own test through
// rabbitmq/topologytest, which records the consumers the service's real setup constructs.

// TestDefinitionsBindBFFEventsToDomainExchanges pins that the BFF /ws/events queue
// receives the events a user can act on: the BFF consumes q.bff.events, which was
// bound to catalog_events only, so evt.order.saga.status.changed (pocv,
// ex.domain.order) and evt.qual.checked (qualification, ex.domain.market) never
// reached any user's WebSocket. The domain exchanges are bound narrowly (not evt.#):
// every other event carries no X-User-ID and would only be a wasted delivery.
func TestDefinitionsBindBFFEventsToDomainExchanges(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "rabbitmq", "definitions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var defs struct {
		Bindings []struct {
			Source, Destination string
			DestinationType     string `json:"destination_type"`
			Key                 string `json:"routing_key"`
		} `json:"bindings"`
	}
	if err := json.Unmarshal(raw, &defs); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"catalog_events":   "evt.#",
		"ex.domain.order":  "evt.order.saga.#",
		"ex.domain.market": "evt.qual.#",
		// the user's cart add that failed after the BFF answered 202 (their events only: see
		// the X-User-ID routing of the BFF's /ws/events hub)
		"ex.domain.commerce": "evt.cart.item.add_failed",
	}
	got := map[string][]string{}
	for _, b := range defs.Bindings {
		if b.Destination == "q.bff.events" && b.DestinationType == "queue" {
			got[b.Source] = append(got[b.Source], b.Key)
		}
	}
	for ex, key := range want {
		if len(got[ex]) != 1 || got[ex][0] != key {
			t.Errorf("q.bff.events must be bound to %s with exactly %s, got %v", ex, key, got[ex])
		}
	}
	if len(got) != len(want) {
		t.Errorf("q.bff.events has bindings from unexpected exchanges: %v", got)
	}
}

// TestDefinitionsBindThePaymentCommandsToAccountPayment pins that the saga's payment commands reach
// Account Payment (the provider of the saga's PAYMENT step) and only it: both the authorize command
// and the void that compensates a payment of a saga that timed out, and the order's cancelled event
// that makes it refund a cancelled order's payment. The consumer binds its own
// routing keys when it subscribes, but the compose and production brokers are provisioned from
// definitions.json alone (the queue is declared passively), so a missing binding silently drops the
// void and leaves the payment captured. The mock-billing stand-in's queue is not bound here: it is
// an opt-in replacement (compose profile mock-billing) that binds when it starts, and a binding in
// the definitions would give every command two answers whenever both providers run.
func TestDefinitionsBindThePaymentCommandsToAccountPayment(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "rabbitmq", "definitions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var defs struct {
		Bindings []struct {
			Source, Destination string
			DestinationType     string `json:"destination_type"`
			Key                 string `json:"routing_key"`
		} `json:"bindings"`
	}
	if err := json.Unmarshal(raw, &defs); err != nil {
		t.Fatal(err)
	}
	var got, mock []string
	for _, b := range defs.Bindings {
		if b.DestinationType != "queue" || b.Source != "ex.domain.order" {
			continue
		}
		switch b.Destination {
		case "q.account.payment.saga":
			got = append(got, b.Key)
		case "q.mock.billing":
			mock = append(mock, b.Key)
		}
	}
	want := []string{CmdPaymentTransactionAuthorize, CmdPaymentVoid, EvtOrderManagementCancelled}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("q.account.payment.saga is bound to %v on ex.domain.order, want %v", got, want)
	}
	if len(mock) != 0 {
		t.Errorf("q.mock.billing is bound to %v on ex.domain.order: it would answer next to Account Payment", mock)
	}
}

// TestDefinitionsBindQuoteAcceptedToPOCV pins that evt.quote.accepted (published by services/quote
// to ex.domain.sales) reaches the POCV queue that starts an order from the quote, with its
// dead-letter queue: an unbound event is dropped by the broker (the publish is non-mandatory), so
// an accepted quote would silently never become an order.
func TestDefinitionsBindQuoteAcceptedToPOCV(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "rabbitmq", "definitions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var defs struct {
		Bindings []struct {
			Source, Destination string
			DestinationType     string `json:"destination_type"`
			Key                 string `json:"routing_key"`
		} `json:"bindings"`
	}
	if err := json.Unmarshal(raw, &defs); err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, b := range defs.Bindings {
		if b.DestinationType == "queue" && (b.Destination == "q.pocv.quote.accepted" || b.Destination == "q.pocv.quote.accepted.dlq") {
			got[b.Destination] = append(got[b.Destination], b.Source+" "+b.Key)
		}
	}
	if want := []string{"ex.domain.sales " + EvtQuoteAccepted}; !slices.Equal(got["q.pocv.quote.accepted"], want) {
		t.Errorf("q.pocv.quote.accepted bindings = %v, want %v", got["q.pocv.quote.accepted"], want)
	}
	if want := []string{"q.pocv.quote.accepted.dlx "}; !slices.Equal(got["q.pocv.quote.accepted.dlq"], want) {
		t.Errorf("q.pocv.quote.accepted.dlq bindings = %v, want %v", got["q.pocv.quote.accepted.dlq"], want)
	}
}
