package rabbitmq

import (
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
)

// dialBrokerTimeout bounds how long dialBroker keeps retrying.
const dialBrokerTimeout = 30 * time.Second

// dialBroker connects to the test broker, retrying transient failures. The container's log
// line and mapped port can be reported ready slightly before the published port reliably
// accepts AMQP connections (connection refused/reset through the container port proxy),
// especially when several test binaries start brokers in parallel under -race.
func dialBroker(url string) (*amqp.Connection, error) {
	deadline := time.Now().Add(dialBrokerTimeout)
	for {
		conn, err := amqp.Dial(url)
		if err == nil || time.Now().After(deadline) {
			return conn, err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// newBrokerConn opens a connection owned by the test, so it does not depend on sharedConn
// still being open (any test that breaks the shared connection would otherwise fail the
// tests that run after it with "channel/connection is not open").
func newBrokerConn(t *testing.T) *amqp.Connection {
	t.Helper()
	conn, err := dialBroker(sharedRabbitURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// resetCustomers empties the customer tables so tests with fixed IDs can be run repeatedly
// (-count=N) against the shared database.
func resetCustomers(t *testing.T) {
	t.Helper()
	require.NoError(t, sharedDB.Exec("TRUNCATE customers CASCADE").Error)
}
