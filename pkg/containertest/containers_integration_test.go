package containertest

import (
	"context"
	"net/http"
	"testing"

	"github.com/moby/moby/api/types/container"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests start real containers, so they need a container runtime (CI has one). Every
// branch around them is covered without one in seams_test.go.

func TestRealPostgresIsLabelledAndCleanedUp(t *testing.T) {
	ctx := context.Background()
	s := &Session{}
	t.Cleanup(func() { _ = s.Cleanup(ctx) })
	url, err := s.Postgres(ctx, "app", "app", "secret")
	require.NoError(t, err)
	assert.Contains(t, url, "/app?")

	c, err := realStartPostgres(ctx, "app", "app", "secret", nil)
	require.NoError(t, err)
	s.Track(c)
	info, err := c.(interface {
		Inspect(context.Context) (*container.InspectResponse, error)
	}).Inspect(ctx)
	require.NoError(t, err)
	assert.Equal(t, RunID(), info.Config.Labels[RunLabel])

	require.NoError(t, s.Cleanup(ctx))
}

func TestRealRabbitMQServesAMQPAndManagement(t *testing.T) {
	ctx := context.Background()
	s := &Session{}
	t.Cleanup(func() { _ = s.Cleanup(ctx) })
	amqpURL, mgmtURL, err := s.RabbitMQ(ctx)
	require.NoError(t, err)

	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	require.NoError(t, conn.Close())

	req, err := http.NewRequest(http.MethodGet, mgmtURL+"/api/overview", nil)
	require.NoError(t, err)
	req.SetBasicAuth("guest", "guest")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestRealStartFailureIsReported(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := &Session{}
	t.Cleanup(func() { _ = s.Cleanup(context.Background()) })
	c, err := realStartPostgres(ctx, "app", "app", "secret", nil)
	assert.Error(t, err)
	if c != nil {
		s.Track(c)
	}
	m, err := realStartRabbitMQ(ctx)
	assert.Error(t, err)
	if m != nil {
		s.Track(m)
	}
}
