package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	prabbit "tmf/pkg/rabbitmq"
	"tmf/services/customer-engagement/internal/adapter/customer"
)

// TestEngagementConsumerOptions_KeepTheRetryDefaults pins the consumer options main.go passes for
// q.customer.engagement. customer.BreakerCooldown is derived from the pkg/rabbitmq retry
// defaults (DefaultMaxRetries, DefaultRetryBackoff): the consumer must still retry with them. An
// option is opaque, so the test counts them: a message timeout and the dead-letter hook. If this
// fails because WithMaxRetries or WithRetryBackoff (or any other option that changes how long an
// event is retried) was added, first revisit customer.BreakerCooldown (its last retry must still
// find the cool-down over), then update the expected count.
func TestEngagementConsumerOptions_KeepTheRetryDefaults(t *testing.T) {
	const wantOptions = 2
	opts := engagementConsumerOptions(func(context.Context, string, []byte, error) {})
	assert.Len(t, opts, wantOptions, "revisit customer.BreakerCooldown before changing the engagement consumer options")

	// The cool-down is still half the wait before the last retry of the defaults.
	assert.Equal(t, (prabbit.DefaultRetryBackoff<<(prabbit.DefaultMaxRetries-1))/2, customer.BreakerCooldown)
}
