package rabbitmq

import (
	"context"
	"errors"
	"time"
)

// RetryPolicy is the bounded, in-process retry applied to a failing delivery: the shared
// gap-006 policy (docs/design/01_architecture_eda.md s.5.1-5.2) the Consumer uses, exposed so a
// service that reads its own deliveries (and so cannot use Consumer) applies exactly the same one.
type RetryPolicy struct {
	// MaxRetries is the number of re-attempts after the first failure (0 means a single attempt).
	MaxRetries int
	// Backoff is the delay before the first retry; each further retry doubles it.
	Backoff time.Duration
}

// DefaultRetryPolicy is DefaultMaxRetries retries after DefaultRetryBackoff, doubling.
var DefaultRetryPolicy = RetryPolicy{MaxRetries: DefaultMaxRetries, Backoff: DefaultRetryBackoff}

// ErrRetryAborted is returned by Retry when its context ended while waiting to retry. The
// caller must neither ack nor nack the delivery: left unacknowledged, the broker redelivers it.
var ErrRetryAborted = errors.New("retry aborted")

// Retry runs fn until it succeeds, fails with a permanent error (IsPermanent), or has failed
// 1+MaxRetries times. It returns the number of attempts made and the last error (nil on success).
// If done is closed or ctx ends while waiting for the next attempt it returns ErrRetryAborted
// (joined with the last attempt's error). onRetry, when not nil, is called before each wait with
// the attempt that just failed, its error and the delay.
func Retry(ctx context.Context, done <-chan struct{}, p RetryPolicy, fn func() error, onRetry func(attempt int, err error, delay time.Duration)) (int, error) {
	for attempt := 0; ; attempt++ {
		err := fn()
		if err == nil {
			return attempt + 1, nil
		}
		if IsPermanent(err) || attempt >= p.MaxRetries {
			return attempt + 1, err
		}
		delay := p.Backoff << attempt
		if onRetry != nil {
			onRetry(attempt+1, err, delay)
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-done:
			timer.Stop()
			return attempt + 1, errors.Join(ErrRetryAborted, err)
		case <-ctx.Done():
			timer.Stop()
			return attempt + 1, errors.Join(ErrRetryAborted, err)
		}
	}
}
