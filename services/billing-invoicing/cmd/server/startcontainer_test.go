package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
)

type fakeContainer struct{ terminated int }

func (f *fakeContainer) Terminate(context.Context, ...testcontainers.TerminateOption) error {
	f.terminated++
	return nil
}

// A starter that blocks (a hung image pull) is cut off by the budget deadline, not left to run.
func TestStartContainerEnforcesDeadline(t *testing.T) {
	calls := 0
	begin := time.Now()
	c, err := startContainer[fakeContainer](context.Background(), time.Now().Add(100*time.Millisecond),
		func(ctx context.Context, _ time.Duration) (*fakeContainer, error) {
			calls++
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(10 * time.Second):
				return &fakeContainer{}, nil
			}
		})
	require.Error(t, err)
	assert.Nil(t, c)
	assert.Equal(t, 1, calls, "the retry finds the budget exhausted")
	assert.Less(t, time.Since(begin), 5*time.Second)
}
