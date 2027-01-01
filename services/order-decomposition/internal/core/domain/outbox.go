package domain

import "time"

// Outbox event statuses. The DAO column default (adapter/repository/dao.go) must equal
// OutboxStatusPending because a struct tag cannot reference a constant.
const (
	OutboxStatusPending   = "PENDING"
	OutboxStatusPublished = "PUBLISHED"
	// OutboxStatusDead marks a row the erasure scrubbed (docs/architecture/PERSONAL_DATA.md s.4.9): its
	// payload is gone and the relay, which selects PENDING rows only, never publishes it. The column
	// has no CHECK constraint, so it needs no migration. It equals erasure.TerminalOutboxStatus
	// (guarded by a test).
	OutboxStatusDead = "DEAD"
)

// OutboxEvent is a message queued for the broker in the transaction that stores the decomposition.
type OutboxEvent struct {
	ID        string
	Topic     string
	Payload   []byte
	Status    string // OutboxStatusPending, OutboxStatusPublished, OutboxStatusDead
	CreatedAt time.Time
}
