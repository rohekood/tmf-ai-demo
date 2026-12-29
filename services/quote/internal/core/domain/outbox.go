package domain

import (
	"encoding/json"
	"time"
)

// Outbox event statuses. The single source for every status literal in the service; the DAO
// column default (adapter/repository/dao.go) must equal OutboxStatusPending because a struct tag
// cannot reference a constant.
const (
	OutboxStatusPending   = "PENDING"
	OutboxStatusPublished = "PUBLISHED"
	// OutboxStatusDead marks a row that must never be relayed: the erase of a customer moved the
	// still-pending rows that named them here (it equals erasure.TerminalOutboxStatus; a test guards that).
	OutboxStatusDead = "DEAD"
)

// TopicQuoteAccepted is the routing key of the event published when a quote is accepted
// (docs/interfaces/quote.json). It equals rabbitmq.EvtQuoteAccepted; a test guards that.
const TopicQuoteAccepted = "evt.quote.accepted"

// OutboxEvent is a message waiting in the transactional outbox (no GORM tags: pure domain).
type OutboxEvent struct {
	ID        string
	Topic     string
	Payload   []byte
	Status    string // OutboxStatusPending, OutboxStatusPublished
	CreatedAt time.Time
}

// AcceptedEvent builds the evt.quote.accepted outbox event of a quote that was just accepted:
// the snapshot an order is started from (docs/interfaces/quote.json).
func AcceptedEvent(id string, q Quote, now time.Time) OutboxEvent {
	payload := struct {
		QuoteID     string     `json:"quoteId"`
		CartID      string     `json:"cartId"`
		CartVersion int        `json:"cartVersion"`
		CustomerID  string     `json:"customerId"`
		AcceptedAt  *time.Time `json:"acceptedAt"`
		ValidUntil  time.Time  `json:"validUntil"`
		Items       []Item     `json:"items"`
		Totals      Totals     `json:"totals"`
	}{q.ID, q.CartID, q.CartVersion, q.CustomerID, q.AcceptedAt, q.ValidUntil, q.Items, q.Totals}
	if payload.Items == nil {
		payload.Items = []Item{}
	}
	// Marshalling strings, numbers and times cannot fail.
	b, _ := json.Marshal(payload)
	return OutboxEvent{ID: id, Topic: TopicQuoteAccepted, Payload: b, Status: OutboxStatusPending, CreatedAt: now.UTC()}
}
