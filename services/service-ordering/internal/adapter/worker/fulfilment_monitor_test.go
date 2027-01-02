package worker_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/adapter/worker"
)

type fakeExpirer struct {
	mu       sync.Mutex
	timeouts []time.Duration
	n        int
	err      error
	called   chan struct{}
	// The compensation retry: what it returns, and the timeouts it was asked with.
	retried, abandoned int
	retryErr           error
	retryTimeouts      []time.Duration
	// The installation timeout: what it returns, and the timeouts it was asked with.
	waited       int
	waitErr      error
	waitTimeouts []time.Duration
}

func (f *fakeExpirer) ExpireAwaitingInstallation(_ context.Context, timeout time.Duration) (int, error) {
	f.mu.Lock()
	f.waitTimeouts = append(f.waitTimeouts, timeout)
	f.mu.Unlock()
	return f.waited, f.waitErr
}

func (f *fakeExpirer) RetryCompensations(_ context.Context, timeout time.Duration) (int, int, error) {
	f.mu.Lock()
	f.retryTimeouts = append(f.retryTimeouts, timeout)
	f.mu.Unlock()
	return f.retried, f.abandoned, f.retryErr
}

func (f *fakeExpirer) ExpireStale(_ context.Context, timeout time.Duration) (int, error) {
	f.mu.Lock()
	f.timeouts = append(f.timeouts, timeout)
	f.mu.Unlock()
	select {
	case f.called <- struct{}{}:
	default:
	}
	return f.n, f.err
}

func logs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestFulfilmentMonitor_TickPassesTheTimeoutAndReportsWhatItDid(t *testing.T) {
	buf := logs(t)
	exp := &fakeExpirer{n: 2}
	worker.NewFulfilmentMonitor(exp, 30*time.Minute, time.Second).Tick(context.Background())
	assert.Equal(t, []time.Duration{30 * time.Minute}, exp.timeouts)
	assert.Contains(t, buf.String(), "service orders timed out")
	assert.Contains(t, buf.String(), "count=2")

	buf.Reset()
	exp.n, exp.err = 0, errors.New("db down")
	worker.NewFulfilmentMonitor(exp, time.Minute, time.Second).Tick(context.Background())
	assert.Contains(t, buf.String(), "tick failed")
	assert.Contains(t, buf.String(), "db down")
	assert.NotContains(t, buf.String(), "timed out count")
}

func TestFulfilmentMonitor_TickRetriesCompensationsAndReportsWhatItDid(t *testing.T) {
	buf := logs(t)
	exp := &fakeExpirer{retried: 2, abandoned: 1}
	worker.NewFulfilmentMonitor(exp, 30*time.Minute, time.Second).Tick(context.Background())
	assert.Equal(t, []time.Duration{30 * time.Minute}, exp.retryTimeouts)
	assert.Contains(t, buf.String(), "compensating deactivations retried")
	assert.Contains(t, buf.String(), "resent=2")
	assert.Contains(t, buf.String(), "abandoned=1")

	buf.Reset()
	exp.retried, exp.abandoned, exp.retryErr = 0, 0, errors.New("db down")
	worker.NewFulfilmentMonitor(exp, time.Minute, time.Second).Tick(context.Background())
	assert.Contains(t, buf.String(), "compensating deactivation retry tick failed")
	assert.NotContains(t, buf.String(), "deactivations retried")
}

func TestFulfilmentMonitor_RunTicksEveryIntervalUntilTheContextEnds(t *testing.T) {
	exp := &fakeExpirer{called: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		worker.NewFulfilmentMonitor(exp, time.Minute, 10*time.Millisecond).Run(ctx)
	}()
	for range 2 {
		select {
		case <-exp.called:
		case <-time.After(20 * time.Second):
			cancel()
			t.Fatal("the monitor did not tick")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the monitor did not stop with its context")
	}
	require.GreaterOrEqual(t, len(exp.timeouts), 2)
}

func TestFulfilmentMonitor_TickExpiresOrdersWaitingForTheirInstallationOnlyWhenAskedTo(t *testing.T) {
	buf := logs(t)
	exp := &fakeExpirer{waited: 2}

	worker.NewFulfilmentMonitor(exp, time.Minute, time.Second).Tick(context.Background())
	assert.Empty(t, exp.waitTimeouts, "no installation timeout, no look")

	worker.NewFulfilmentMonitor(exp, time.Minute, time.Second).WithInstallationTimeout(720 * time.Hour).Tick(context.Background())
	assert.Equal(t, []time.Duration{720 * time.Hour}, exp.waitTimeouts, "the installation timeout is its own, not the fulfilment one")
	assert.Contains(t, buf.String(), "service orders timed out waiting for their installation")
	assert.Contains(t, buf.String(), "count=2")

	buf.Reset()
	exp.waited, exp.waitErr = 0, errors.New("db down")
	worker.NewFulfilmentMonitor(exp, time.Minute, time.Second).WithInstallationTimeout(time.Hour).Tick(context.Background())
	assert.Contains(t, buf.String(), "installation timeout tick failed")
	assert.Contains(t, buf.String(), "db down")
	assert.NotContains(t, buf.String(), "timed out waiting")
}
