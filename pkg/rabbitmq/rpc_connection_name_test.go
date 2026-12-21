package rabbitmq_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
)

// WithConnectionName labels the connection the broker UI lists, including the one
// the client redials after a loss.
func TestRPCClient_WithConnectionName(t *testing.T) {
	c, err := rabbitmq.NewRPCClient(amqpURL, rabbitmq.WithConnectionName("tmf-test-rpc"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })

	require.Equal(t, "tmf-test-rpc", c.Connection().Config.Properties["connection_name"])
	require.NotZero(t, c.Connection().Config.Heartbeat, "the default heartbeat must be kept")
}
