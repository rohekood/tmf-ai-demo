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

// The real Postgres and RabbitMQ starters must run under the ctx startContainer hands them, or the
// budget deadline would not cover the image pull and container create. With a cancelled ctx a
// starter that uses it fails with context.Canceled and creates no container; one that shadowed it
// with the outer context would go on to start a container.
func TestRealStartersUseTheGivenContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	pg, err := runPostgres(ctx, time.Minute)
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, pg)

	rmq, err := runRabbitMQ(ctx, time.Minute)
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, rmq)
}
