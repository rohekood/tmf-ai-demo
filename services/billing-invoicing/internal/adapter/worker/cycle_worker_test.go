package worker_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/billing-invoicing/internal/adapter/worker"
	"tmf/services/billing-invoicing/internal/core/domain"
)

// cycler counts the passes and answers the same result to each.
type cycler struct {
	calls atomic.Int64
	res   domain.CycleResult
	err   error
}

func (c *cycler) RunCycle(context.Context) (domain.CycleResult, error) {
	c.calls.Add(1)
	return c.res, c.err
}

func TestCycleWorker_PassesAtOnceAndEveryInterval(t *testing.T) {
	for name, c := range map[string]*cycler{
		"not due": {}, "billing": {res: domain.CycleResult{Period: "2026-12", Due: true, Accounts: 2, Failed: 1, Bills: 1}}, "failing": {err: errors.New("db down")},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			worker.NewCycleWorker(c, 10*time.Millisecond).Start(ctx)
		}()
		require.Eventually(t, func() bool { return c.calls.Load() >= 3 }, 5*time.Second, 5*time.Millisecond, name+": a pass at start, then one per tick")
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal(name + ": the worker did not stop with its context")
		}
	}
}

func TestCycleWorker_AFinishedContextStillMakesTheFirstPassOnlyOnce(t *testing.T) {
	c := &cycler{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	worker.NewCycleWorker(c, time.Hour).Start(ctx)
	assert.Equal(t, int64(1), c.calls.Load())
}
