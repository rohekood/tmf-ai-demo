package rabbitmq

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestExponentialBackoff_DoublesToTheCapWithJitter(t *testing.T) {
	low := ExponentialBackoff(time.Second, 30*time.Second, func() float64 { return 0 })
	high := ExponentialBackoff(time.Second, 30*time.Second, func() float64 { return 0.999999 })

	for attempt, full := range map[int]time.Duration{0: time.Second, 1: 2 * time.Second, 2: 4 * time.Second, 4: 16 * time.Second, 5: 30 * time.Second, 6: 30 * time.Second, 40: 30 * time.Second, math.MaxInt32: 30 * time.Second} {
		assert.Equal(t, full, low(attempt), "attempt %d lower jitter bound", attempt)
		assert.InDelta(t, float64(full+full/2), float64(high(attempt)), float64(time.Millisecond), "attempt %d upper jitter bound", attempt)
	}
}

func TestExponentialBackoff_DefaultJitterStaysInRange(t *testing.T) {
	b := ExponentialBackoff(time.Second, 30*time.Second, nil)
	for i := 0; i < 200; i++ {
		d := b(2)
		assert.GreaterOrEqual(t, d, 2*time.Second)
		assert.Less(t, d, 6*time.Second+1)
	}
}

func TestExponentialBackoff_BaseAboveCapIsCapped(t *testing.T) {
	b := ExponentialBackoff(time.Minute, time.Second, func() float64 { return 0 })
	assert.Equal(t, time.Second, b(0))
}

// The default backoff never pauses less than the 2s fixed delay it replaced, whatever the attempt
// and jitter.
func TestExponentialBackoff_DefaultNeverPausesUnderTwoSeconds(t *testing.T) {
	for _, j := range []float64{0, 0.5, 0.999999} {
		b := ExponentialBackoff(defaultSuperviseRetryMin, defaultSuperviseRetryMax, func() float64 { return j })
		for attempt := 0; attempt < 100; attempt++ {
			assert.GreaterOrEqual(t, b(attempt), 2*time.Second, "attempt %d jitter %v", attempt, j)
		}
	}
	assert.Equal(t, 2*time.Second, ExponentialBackoff(defaultSuperviseRetryMin, defaultSuperviseRetryMax, func() float64 { return 0 })(0))
}
