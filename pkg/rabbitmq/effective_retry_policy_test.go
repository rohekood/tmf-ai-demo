package rabbitmq

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestEffectiveRetryPolicy(t *testing.T) {
	t.Run("defaults without retry options", func(t *testing.T) {
		assert.Equal(t, DefaultRetryPolicy, EffectiveRetryPolicy())
		// Unrelated options leave the retry settings alone.
		assert.Equal(t, DefaultRetryPolicy, EffectiveRetryPolicy(WithMessageTimeout(time.Second), WithPrefetch(3)))
	})
	t.Run("retry options override", func(t *testing.T) {
		got := EffectiveRetryPolicy(WithMaxRetries(7), WithRetryBackoff(3*time.Second))
		assert.Equal(t, RetryPolicy{MaxRetries: 7, Backoff: 3 * time.Second}, got)
	})
}
