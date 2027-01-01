package usecase_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/geo-address/internal/usecase"
)

type stubPruner struct {
	n     int64
	err   error
	calls atomic.Int32
	ran   chan struct{}
}

func (s *stubPruner) Prune(context.Context) (int64, error) {
	s.calls.Add(1)
	select {
	case s.ran <- struct{}{}:
	default:
	}
	return s.n, s.err
}

func newJob(p *stubPruner) (*usecase.PruneRegister, *bytes.Buffer) {
	var logs bytes.Buffer
	return usecase.NewPruneRegister(p, slog.New(slog.NewJSONHandler(&logs, nil))), &logs
}

func TestPruneRegisterRunLogsTheCountOnly(t *testing.T) {
	job, logs := newJob(&stubPruner{n: 3})
	require.NoError(t, job.Run(context.Background()))
	assert.Contains(t, logs.String(), "expired addresses deleted")
	assert.Contains(t, logs.String(), `"rows":3`)
}

func TestPruneRegisterRunIsSilentWhenNothingExpired(t *testing.T) {
	job, logs := newJob(&stubPruner{})
	require.NoError(t, job.Run(context.Background()))
	assert.Empty(t, logs.String())
}

// A failed batch still reports what earlier batches deleted.
func TestPruneRegisterRunReportsAFailureAndThePartialCount(t *testing.T) {
	job, logs := newJob(&stubPruner{n: 2, err: errors.New("boom")})
	err := job.Run(context.Background())
	assert.ErrorContains(t, err, "prune addresses")
	assert.ErrorContains(t, err, "boom")
	assert.Contains(t, logs.String(), `"rows":2`)
}

// RunEvery prunes at start, again at each tick, logs a failure and keeps going, and returns when
// the context ends. Every wait is bounded.
func TestPruneRegisterRunEvery(t *testing.T) {
	p := &stubPruner{err: errors.New("boom"), ran: make(chan struct{}, 16)}
	job, logs := newJob(p)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { job.RunEvery(ctx, 5*time.Millisecond); close(done) }()

	for range 3 {
		select {
		case <-p.ran:
		case <-time.After(30 * time.Second):
			t.Fatal("the job did not run again")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("RunEvery did not return after the context ended")
	}
	assert.GreaterOrEqual(t, p.calls.Load(), int32(3))
	assert.Contains(t, logs.String(), "address retention job failed")
}

// A run that fails because the service is shutting down is not logged as a failure.
func TestPruneRegisterRunEveryDoesNotLogTheShutdown(t *testing.T) {
	p := &stubPruner{err: context.Canceled}
	job, logs := newJob(p)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() { job.RunEvery(ctx, time.Hour); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("RunEvery did not return")
	}
	assert.NotContains(t, logs.String(), "retention job failed")
}

// The job also prunes what Also adds, after the addresses, logs each count under its own name, and
// a failing step does not stop the next one: the error joins them.
func TestPruneRegisterAlsoPrunesTheOtherStepsAndJoinsTheirErrors(t *testing.T) {
	records := &stubPruner{n: 4, err: errors.New("records boom")}
	job, logs := newJob(&stubPruner{n: 2, err: errors.New("addresses boom")})
	job = job.Also("validations and checks", records)

	err := job.Run(context.Background())
	assert.ErrorContains(t, err, "prune addresses: addresses boom")
	assert.ErrorContains(t, err, "prune validations and checks: records boom")
	assert.Contains(t, logs.String(), "expired addresses deleted")
	assert.Contains(t, logs.String(), "expired validations and checks deleted")
	assert.Contains(t, logs.String(), `"rows":4`)
	assert.EqualValues(t, 1, records.calls.Load(), "the step ran though the addresses failed")
}
