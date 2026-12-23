package repository_test

import (
	"context"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/adapter/repository"
	"tmf/services/shopping-cart/internal/core/domain"

	"github.com/stretchr/testify/assert"
)

// A catalog event whose offering id is not a uuid makes PostgreSQL fail with SQLSTATE 22P02.
// That must reach the consumer as a permanent error (dead-lettered at once, not retried as
// transient); a failure that is not a data exception must stay retryable.
func TestPostgresRepo_UpsertPriceInvalidUUIDIsPermanent(t *testing.T) {
	repo := repository.NewCartRepository(setupDB(t))

	err := repo.UpsertPrice(context.Background(), &domain.ProductPrice{ID: "o1", UnitAmount: 1, Currency: "EUR", UpdatedAt: time.Now().UTC()})
	assert.Error(t, err)
	assert.True(t, rabbitmq.IsPermanent(err), "invalid uuid: %v", err)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	err = repo.UpsertPrice(cancelled, &domain.ProductPrice{ID: "0b1c3a52-7e0f-4d6e-9a53-3f6f1c2d8e41", UnitAmount: 1, Currency: "EUR", UpdatedAt: time.Now().UTC()})
	assert.Error(t, err)
	assert.False(t, rabbitmq.IsPermanent(err), "cancelled context: %v", err)
}
