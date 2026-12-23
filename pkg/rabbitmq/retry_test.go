package rabbitmq

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRetry(t *testing.T) {
	boom := errors.New("boom")
	p := RetryPolicy{MaxRetries: 3, Backoff: time.Millisecond}

	t.Run("success on first attempt", func(t *testing.T) {
		n, err := Retry(context.Background(), nil, p, func() error { return nil }, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, n)
	})

	t.Run("transient error is retried then succeeds, with doubling delays", func(t *testing.T) {
		calls := 0
		var delays []time.Duration
		n, err := Retry(context.Background(), nil, p, func() error {
			calls++
			if calls < 3 {
				return boom
			}
			return nil
		}, func(attempt int, err error, d time.Duration) {
			assert.Equal(t, calls, attempt)
			assert.Equal(t, boom, err)
			delays = append(delays, d)
		})
		require.NoError(t, err)
		assert.Equal(t, 3, n)
		assert.Equal(t, []time.Duration{time.Millisecond, 2 * time.Millisecond}, delays)
	})

	t.Run("permanent error is not retried", func(t *testing.T) {
		calls := 0
		n, err := Retry(context.Background(), nil, p, func() error { calls++; return Permanent(boom) }, nil)
		assert.ErrorIs(t, err, boom)
		assert.Equal(t, 1, n)
		assert.Equal(t, 1, calls)
	})

	t.Run("gives up after MaxRetries retries", func(t *testing.T) {
		calls := 0
		n, err := Retry(context.Background(), nil, p, func() error { calls++; return boom }, nil)
		assert.Equal(t, boom, err)
		assert.Equal(t, 4, n)
		assert.Equal(t, 4, calls)
	})

	t.Run("zero retries is a single attempt", func(t *testing.T) {
		calls := 0
		_, err := Retry(context.Background(), nil, RetryPolicy{}, func() error { calls++; return boom }, nil)
		assert.Equal(t, boom, err)
		assert.Equal(t, 1, calls)
	})

	t.Run("done channel aborts the wait", func(t *testing.T) {
		done := make(chan struct{})
		close(done)
		n, err := retryWithin(t, context.Background(), done, func() error { return boom })
		assert.ErrorIs(t, err, ErrRetryAborted)
		assert.ErrorIs(t, err, boom)
		assert.Equal(t, 1, n)
	})

	t.Run("context end aborts the wait", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		n, err := retryWithin(t, ctx, nil, func() error { return boom })
		assert.ErrorIs(t, err, ErrRetryAborted)
		assert.Equal(t, 1, n)
	})
}

// retryWithin runs Retry with a one-hour backoff and a bounded deadline: an abort that does not
// happen at the first wait fails the test by assertion after a second instead of hanging it.
func retryWithin(t *testing.T, ctx context.Context, done <-chan struct{}, fn func() error) (int, error) {
	t.Helper()
	type result struct {
		n   int
		err error
	}
	ch := make(chan result, 1)
	go func() {
		n, err := Retry(ctx, done, RetryPolicy{MaxRetries: 3, Backoff: time.Hour}, fn, nil)
		ch <- result{n, err}
	}()
	select {
	case r := <-ch:
		return r.n, r.err
	case <-time.After(time.Second):
		require.FailNow(t, "Retry did not abort at the first wait")
		return 0, nil
	}
}

func TestDefaultRetryPolicy(t *testing.T) {
	assert.Equal(t, DefaultMaxRetries, DefaultRetryPolicy.MaxRetries)
	assert.Equal(t, DefaultRetryBackoff, DefaultRetryPolicy.Backoff)
}

type sqlStateErr string

func (e sqlStateErr) Error() string    { return "ERROR: " + string(e) }
func (e sqlStateErr) SQLState() string { return string(e) }

func TestIsPermanent_DatabaseErrors(t *testing.T) {
	for state, want := range map[string]bool{
		"22P02": true,  // invalid input syntax for type uuid
		"22003": true,  // numeric value out of range
		"40001": false, // serialization failure
		"40P01": false, // deadlock detected
		"08006": false, // connection failure
		"57014": false, // query canceled (timeout)
		"23505": false, // unique violation: callers decide (a lost race is handled upstream)
	} {
		wrapped := fmt.Errorf("get saga: %w", sqlStateErr(state))
		assert.Equal(t, want, IsPermanent(wrapped), state)
	}
}
