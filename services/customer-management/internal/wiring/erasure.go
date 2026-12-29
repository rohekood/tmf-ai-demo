// Package wiring assembles the erasure service over Postgres for the three binaries that run it: the
// server, the erasure-replay command and the erasure-void command.
package wiring

import (
	"time"

	"gorm.io/gorm"

	kit "tmf/pkg/erasure"
	"tmf/services/customer-management/internal/infrastructure/postgres"
	"tmf/services/customer-management/internal/privacy"
)

// Erasure is the erasure service with the store it runs on.
type Erasure struct {
	Service *privacy.Service
	Store   *postgres.ErasureStore
	Outbox  *postgres.OutboxRepository
}

// NewErasure builds the service over db. The outbox publisher stores evt.customer.deleted in the
// outbox of the same transaction as the delete; the server's relay publishes it.
func NewErasure(db *gorm.DB, keys *kit.Keys, journal privacy.Journal, expected []string, outboxRetention time.Duration) *Erasure {
	tm := postgres.NewTransactionManager(db)
	outboxRepo := postgres.NewOutboxRepository(db)
	store := postgres.NewErasureStore(db, tm)
	svc := privacy.New(privacy.Config{
		ExpectedServices: expected,
		OutboxRetention:  outboxRetention,
		SystemUser:       postgres.SystemUser,
	}, keys, journal, store, store, tm, postgres.NewCustomerRepository(db), postgres.NewOutboxPublisher(outboxRepo))
	return &Erasure{Service: svc, Store: store, Outbox: outboxRepo}
}
