package rabbitmq

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestQueueArguments_DefaultIsOnlyTheDeadLetterExchange(t *testing.T) {
	q, dlq := QueueArguments("q.x")
	assert.Equal(t, map[string]any{"x-dead-letter-exchange": "q.x.dlx"}, map[string]any(q))
	assert.Empty(t, dlq)
}

func TestQueueArguments_Options(t *testing.T) {
	q, dlq := QueueArguments("q.x",
		WithQueueMessageTTL(15*time.Second),
		WithDeadLetterQueueMaxLength(1000),
		WithDeadLetterExchange("shared.dlx"))
	assert.Equal(t, map[string]any{
		"x-dead-letter-exchange": "shared.dlx",
		"x-message-ttl":          int64(15000),
	}, map[string]any(q))
	assert.Equal(t, map[string]any{"x-max-length": int64(1000)}, map[string]any(dlq))
}

func TestQueueArguments_NonPositiveValuesAreIgnored(t *testing.T) {
	q, dlq := QueueArguments("q.x", WithQueueMessageTTL(0), WithQueueMessageTTL(-time.Second),
		WithDeadLetterQueueMaxLength(0), WithDeadLetterQueueMaxLength(-1))
	assert.NotContains(t, q, "x-message-ttl")
	assert.Empty(t, dlq)
}

func TestQueueArguments_SubMillisecondTTLRoundsUpToOneMillisecond(t *testing.T) {
	q, _ := QueueArguments("q.x", WithQueueMessageTTL(time.Microsecond))
	assert.Equal(t, int64(1), q["x-message-ttl"])
}
