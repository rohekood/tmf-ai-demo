package main

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	prabbit "tmf/pkg/rabbitmq"
	"tmf/services/customer-engagement/internal/adapter/customer"
)

// TestEngagementConsumerOptions_KeepTheRetryDefaults pins what the q.customer.engagement consumer
// retries with. customer.BreakerCooldown is derived from the pkg/rabbitmq retry defaults
// (DefaultMaxRetries, DefaultRetryBackoff): the options main.go passes must leave them as they
// are. The test reads the effective settings (prabbit.EffectiveRetryPolicy) rather than counting
// opaque options, so it fails only when a retry setting really changes. If it does, first revisit
// customer.BreakerCooldown (its last retry must still find the cool-down over).
func TestEngagementConsumerOptions_KeepTheRetryDefaults(t *testing.T) {
	opts := engagementConsumerOptions(func(context.Context, string, []byte, error) {})
	got := prabbit.EffectiveRetryPolicy(opts...)
	assert.Equal(t, prabbit.DefaultMaxRetries, got.MaxRetries, "revisit customer.BreakerCooldown before changing the engagement consumer retries")
	assert.Equal(t, prabbit.DefaultRetryBackoff, got.Backoff, "revisit customer.BreakerCooldown before changing the engagement consumer retries")

	// The cool-down is still half the wait before the last retry of the effective settings.
	assert.Equal(t, (got.Backoff<<(got.MaxRetries-1))/2, customer.BreakerCooldown)
}
