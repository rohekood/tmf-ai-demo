package rabbitmq

import (
	"testing"

	pkgrmq "tmf/pkg/rabbitmq"
)

func TestClient_Connected(t *testing.T) {
	if (&Client{}).Connected() {
		t.Error("a client without an RPC client must not be connected")
	}
	if (&Client{RPCClient: &pkgrmq.RPCClient{}}).Connected() {
		t.Error("an RPC client that never connected must not be connected")
	}

	c, err := NewClient(brokerURL)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Connected() {
		t.Error("a live client must be connected")
	}
	// The broker UI label for the RPC connection (also what the debug channel uses).
	if got := c.Connection().Config.Properties["connection_name"]; got != ConnectionName {
		t.Errorf("connection_name = %v, want %s", got, ConnectionName)
	}
	conn := c.Connection()
	c.Close()
	if !conn.IsClosed() {
		t.Error("Close must close the connection")
	}
}
