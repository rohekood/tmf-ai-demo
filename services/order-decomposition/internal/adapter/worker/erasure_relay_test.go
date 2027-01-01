package worker_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/order-decomposition/internal/adapter/repository"
	"tmf/services/order-decomposition/internal/adapter/worker"
	"tmf/services/order-decomposition/internal/core/domain"
)

// The confirmation of an erase goes to privacy.events with no user, whatever its row holds; the rows
// the erase made DEAD are never relayed; every other event keeps the service's exchange and headers.
func TestOutboxWorker_RelaysTheConfirmationToPrivacyEventsWithoutAUser(t *testing.T) {
	db := setupDB(t)
	require.NoError(t, db.Where("status = ?", "PENDING").Delete(&repository.OutboxTable{}).Error)
	headers := []byte(`{"user":"u-1","X-User-ID":"u-1","X-Correlation-ID":"c-1"}`)
	mk := func(topic, status string) string {
		id := uuid.NewString()
		require.NoError(t, db.Create(&repository.OutboxTable{
			ID: id, Topic: topic, Payload: []byte(`{}`), Status: status, CreatedAt: time.Now().UTC(), Headers: headers,
		}).Error)
		return id
	}
	mk(erasure.ConfirmationRoutingKey, domain.OutboxStatusPending)
	mk(domain.TopicServiceOrderCreate, domain.OutboxStatusPending)
	dead := mk(domain.TopicServiceOrderCreate, domain.OutboxStatusDead)

	type call struct {
		exchange, key string
		user, userID  any
	}
	var calls []call
	pub := new(MockPublisher)
	pub.On("Publish", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Run(func(a mock.Arguments) {
		ctx := a.Get(0).(context.Context)
		calls = append(calls, call{
			exchange: a.String(1), key: a.String(2),
			user: ctx.Value(rabbitmq.Key(rabbitmq.HeaderUser)), userID: ctx.Value(rabbitmq.Key(rabbitmq.HeaderUserID)),
		})
	}).Return(nil)

	worker.NewOutboxWorker(db, pub, "ex.domain.service").ProcessEvents(context.Background())

	byKey := map[string]call{}
	for _, c := range calls {
		byKey[c.key] = c
	}
	require.Len(t, calls, 2, "the DEAD row is never relayed")
	conf := byKey[erasure.ConfirmationRoutingKey]
	assert.Equal(t, erasure.ConfirmationExchange, conf.exchange)
	assert.Nil(t, conf.user)
	assert.Nil(t, conf.userID)
	cmd := byKey[domain.TopicServiceOrderCreate]
	assert.Equal(t, "ex.domain.service", cmd.exchange)
	assert.Equal(t, "u-1", cmd.userID, "a command keeps its stored identity")
	var status string
	require.NoError(t, db.Model(&repository.OutboxTable{}).Where("id = ?", dead).Select("status").Scan(&status).Error)
	assert.Equal(t, domain.OutboxStatusDead, status)
}
