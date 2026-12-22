package rabbitmq

import (
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
)

func newTestPubChannel(returns <-chan amqp.Return) *pubChannel {
	return &pubChannel{returns: returns, pending: map[string]struct{}{}, got: map[string]amqp.Return{}}
}

// Returns are matched on MessageId whatever order they arrive in and whoever drains them, and
// returns nobody is waiting for are dropped instead of accumulating.
func TestPubChannelFinishMatchesReturnsByMessageID(t *testing.T) {
	rc := make(chan amqp.Return, 8)
	c := newTestPubChannel(rc)
	c.expect("a")
	c.expect("b")
	c.expect("c")

	rc <- amqp.Return{MessageId: "b", ReplyCode: 312}
	rc <- amqp.Return{MessageId: "stale", ReplyCode: 312}

	// "a" drains both returns but only keeps the one a pending publish owns.
	_, ok := c.finish("a")
	assert.False(t, ok, "a was routed: no return for it")
	r, ok := c.finish("b")
	assert.True(t, ok)
	assert.Equal(t, uint16(312), r.ReplyCode)
	_, ok = c.finish("b")
	assert.False(t, ok, "a return is reported once")
	_, ok = c.finish("c")
	assert.False(t, ok)
	assert.Empty(t, c.pending)
	assert.Empty(t, c.got)
}

// A closed listener (the channel shut down) ends the drain instead of spinning.
func TestPubChannelFinishStopsOnClosedListener(t *testing.T) {
	rc := make(chan amqp.Return, 1)
	c := newTestPubChannel(rc)
	c.expect("a")
	close(rc)
	_, ok := c.finish("a")
	assert.False(t, ok)
}
