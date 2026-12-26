package worker_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/assurance/internal/adapter/worker"
)

type fakeBreacher struct {
	calls atomic.Int64
	n     int
	err   error
}

func (f *fakeBreacher) BreachOverdue(context.Context) (int, error) {
	f.calls.Add(1)
	return f.n, f.err
}

func TestSLAMonitor_TickLogsWhatItDid(t *testing.T) {
	buf := captureLog(t)
	worker.NewSLAMonitor(&fakeBreacher{n: 2}, time.Hour).Tick(context.Background())
	assert.Contains(t, buf.String(), "tickets breached their SLA")
	assert.Contains(t, buf.String(), "count=2")

	buf = captureLog(t)
	worker.NewSLAMonitor(&fakeBreacher{err: errors.New("db down")}, time.Hour).Tick(context.Background())
	assert.Contains(t, buf.String(), "SLA monitor tick failed")
	assert.Contains(t, buf.String(), "db down")
	assert.NotContains(t, buf.String(), "tickets breached")
}

func TestSLAMonitor_RunTicksUntilTheContextEnds(t *testing.T) {
	svc := &fakeBreacher{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { worker.NewSLAMonitor(svc, 5*time.Millisecond).Run(ctx); close(done) }()

	require.Eventually(t, func() bool { return svc.calls.Load() >= 2 }, 10*time.Second, 5*time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the monitor did not stop")
	}
}
