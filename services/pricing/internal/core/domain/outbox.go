package domain

import (
	"time"
)

// Outbox event statuses. The single source for every status literal in the
// service; the DAO column default (adapter/repository/dao.go) must equal
// OutboxStatusPending because a struct tag cannot reference a constant.
const (
	OutboxStatusPending   = "PENDING"
	OutboxStatusPublished = "PUBLISHED"
	// OutboxStatusDead marks a row that must never be relayed: the erase of a customer moved the
	// still-pending rows that named them here (it equals erasure.TerminalOutboxStatus; a test guards that).
	OutboxStatusDead = "DEAD"
)

// Pure Domain (No GORM tags)
type OutboxEvent struct {
	ID        string
	Topic     string
	Payload   []byte
	Status    string // OutboxStatusPending, OutboxStatusPublished
	CreatedAt time.Time
}
