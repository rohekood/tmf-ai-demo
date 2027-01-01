package usecase_test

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

	"tmf/services/qualification/internal/usecase"
)

type fakeSessionPruner struct {
	mu    sync.Mutex
	calls int
	n     int64
	errs  []error // the error of each call in turn; none left: nil
}

func (f *fakeSessionPruner) Prune(context.Context) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		return 0, err
	}
	return f.n, nil
}

func (f *fakeSessionPruner) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// lockedBuffer is a log sink the job's goroutine and the test can share.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestPruneSessions_RunLogsACountAndReturnsAFailure(t *testing.T) {
	var logs lockedBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))

	p := &fakeSessionPruner{n: 3}
	require.NoError(t, usecase.NewPruneSessions(p, logger).Run(context.Background()))
	assert.Contains(t, logs.String(), "expired qualification sessions deleted")
	assert.Contains(t, logs.String(), "rows=3")

	boom := errors.New("boom")
	err := usecase.NewPruneSessions(&fakeSessionPruner{errs: []error{boom}}, logger).Run(context.Background())
	assert.ErrorIs(t, err, boom)
	assert.Contains(t, err.Error(), "prune sessions")
}

// A failing run is logged and tried again at the next tick; the job stops with its context.
func TestPruneSessions_RunEveryRetriesAFailedRunAndStopsWithItsContext(t *testing.T) {
	var logs lockedBuffer
	p := &fakeSessionPruner{errs: []error{errors.New("boom")}, n: 1}
	job := usecase.NewPruneSessions(p, slog.New(slog.NewTextHandler(&logs, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); job.RunEvery(ctx, 5*time.Millisecond) }()

	require.Eventually(t, func() bool { return p.count() >= 3 }, 10*time.Second, 5*time.Millisecond, "runs at start and at every tick")
	cancel()
	<-done
	assert.Contains(t, logs.String(), "session retention job failed")
	assert.Contains(t, logs.String(), "boom")
}

// A run that fails because the service is shutting down is not logged as a failure.
func TestPruneSessions_RunEveryDoesNotLogAFailureCausedByShutdown(t *testing.T) {
	var logs lockedBuffer
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := &fakeSessionPruner{errs: []error{context.Canceled}}
	usecase.NewPruneSessions(p, slog.New(slog.NewTextHandler(&logs, nil))).RunEvery(ctx, time.Hour)
	assert.Equal(t, 1, p.count())
	assert.NotContains(t, logs.String(), "failed")
}
