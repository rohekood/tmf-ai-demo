package domain

import "time"

// Outbox event statuses. The DAO column default (adapter/repository/dao.go) must equal
// OutboxStatusPending because a struct tag cannot reference a constant.
const (
	OutboxStatusPending   = "PENDING"
	OutboxStatusPublished = "PUBLISHED"
)

// OutboxEvent is a message queued for the broker in the transaction that stores the decomposition.
type OutboxEvent struct {
	ID        string
	Topic     string
	Payload   []byte
	Status    string // OutboxStatusPending, OutboxStatusPublished
	CreatedAt time.Time
}
