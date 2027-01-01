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
)

// dunner counts the passes and answers the scripted result of each (the last one repeats).
type dunner struct {
	calls atomic.Int64
	moved int
	err   error
}

func (d *dunner) DunningPass(context.Context) (int, error) {
	d.calls.Add(1)
	return d.moved, d.err
}

func TestDunningWorker_PassesAtOnceAndEveryInterval(t *testing.T) {
	for name, d := range map[string]*dunner{"quiet": {}, "moving": {moved: 2}, "failing": {err: errors.New("db down")}} {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			worker.NewDunningWorker(d, 10*time.Millisecond).Start(ctx)
		}()
		require.Eventually(t, func() bool { return d.calls.Load() >= 3 }, 5*time.Second, 5*time.Millisecond, name+": a pass at start, then one per tick")
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal(name + ": the worker did not stop with its context")
		}
	}
}

func TestDunningWorker_AFinishedContextStillRunsTheFirstPassOnlyOnce(t *testing.T) {
	d := &dunner{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	worker.NewDunningWorker(d, time.Hour).Start(ctx)
	assert.Equal(t, int64(1), d.calls.Load())
}
