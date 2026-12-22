package rabbitmq

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// topology says which parts of the broker topology a test vhost contains.
type topology struct{ dlq, dlx, cmdQ, cmdX, evtQ, evtX bool }

var fullTopology = topology{true, true, true, true, true, true}

// newVhostConn creates an empty RabbitMQ virtual host (removed on cleanup), declares the
// requested topology in it and returns a connection to it. Using a private vhost lets a test
// leave out pieces of the topology without disturbing the shared queues other tests use.
func newVhostConn(t *testing.T, topo topology) *amqp.Connection {
	t.Helper()
	ctx := context.Background()
	vhost := fmt.Sprintf("t-%d", time.Now().UnixNano())
	for _, cmd := range [][]string{
		{"rabbitmqctl", "add_vhost", vhost},
		{"rabbitmqctl", "set_permissions", "-p", vhost, "guest", ".*", ".*", ".*"},
	} {
		code, out, err := rabbitInstance.Exec(ctx, cmd)
		require.NoError(t, err)
		require.Zero(t, code, "%v", out)
	}
	t.Cleanup(func() { _, _, _ = rabbitInstance.Exec(ctx, []string{"rabbitmqctl", "delete_vhost", vhost}) })

	conn, err := dialBroker(strings.TrimSuffix(sharedRabbitURL, "/") + "/" + vhost)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	exchange := func(ok bool, name, kind string) {
		if ok {
			require.NoError(t, ch.ExchangeDeclare(name, kind, true, false, false, false, nil))
		}
	}
	queue := func(ok bool, name string) {
		if ok {
			_, err := ch.QueueDeclare(name, true, false, false, false, nil)
			require.NoError(t, err)
		}
	}
	exchange(topo.dlx, DeadLetterExchange, "fanout")
	exchange(topo.cmdX, CommandExchange, "topic")
	exchange(topo.evtX, EventExchange, "topic")
	queue(topo.dlq, DeadLetterQueue)
	queue(topo.cmdQ, CustomerQueue)
	queue(topo.evtQ, EventQueue)
	return conn
}

func TestListener_Start_FailsWhenTopologyIsIncomplete(t *testing.T) {
	cases := []struct {
		name string
		topo topology
		want string
	}{
		{"dead letter queue missing", topology{}, "failed to declare DLQ"},
		{"dead letter exchange missing", topology{dlq: true}, "failed to bind DLQ to DLX"},
		{"command queue missing", topology{dlq: true, dlx: true}, "failed to declare queue"},
		{"command exchange missing", topology{dlq: true, dlx: true, cmdQ: true}, "failed to bind command queue"},
		{"event queue missing", topology{dlq: true, dlx: true, cmdQ: true, cmdX: true}, "failed to declare event queue"},
		{"event exchange missing", topology{true, true, true, true, true, false}, "failed to bind event queue"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, err := NewListener(newVhostConn(t, tc.topo))
			require.NoError(t, err)
			err = l.Start(context.Background(), &Handlers{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestListener_Start_FailsWhenAQueueAlreadyHasAnExclusiveConsumer(t *testing.T) {
	for queue, want := range map[string]string{
		CustomerQueue: "failed to consume commands",
		EventQueue:    "failed to consume events",
	} {
		t.Run(queue, func(t *testing.T) {
			conn := newVhostConn(t, fullTopology)
			other, err := conn.Channel()
			require.NoError(t, err)
			_, err = other.Consume(queue, "", true, true, false, false, nil)
			require.NoError(t, err)

			l, _ := NewListener(conn)
			err = l.Start(context.Background(), &Handlers{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), want)
		})
	}
}

func TestListener_Start_ReturnsWhenBrokerConnectionIsLost(t *testing.T) {
	conn := newVhostConn(t, fullTopology)
	l, _ := NewListener(conn)
	errc := make(chan error, 1)
	go func() { errc <- l.Start(context.Background(), &Handlers{}) }()

	time.Sleep(500 * time.Millisecond) // let Start begin consuming
	require.NoError(t, conn.Close())

	select {
	case err := <-errc:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "command delivery channel closed")
	case <-time.After(10 * time.Second):
		t.Fatal("Start kept running after the connection closed")
	}
}

func TestListener_GetHandler_LogInteraction(t *testing.T) {
	h, ok := (&Listener{}).GetHandler(CmdCustomerLogInteraction, &Handlers{})
	assert.True(t, ok)
	assert.NotNil(t, h)
}

// fakeAck records acknowledgements so settle/dispatch can be checked without a broker.
type fakeAck struct {
	ackErr, nackErr error
	acks, nacks     int
}

func (f *fakeAck) Ack(uint64, bool) error        { f.acks++; return f.ackErr }
func (f *fakeAck) Nack(uint64, bool, bool) error { f.nacks++; return f.nackErr }
func (f *fakeAck) Reject(uint64, bool) error     { return nil }

func TestSettle(t *testing.T) {
	cases := []struct {
		name         string
		handlerErr   error
		ackErr       error
		nackErr      error
		acks, nacks  int
		wantNoPanics bool
	}{
		{name: "success acks", acks: 1},
		{name: "ack failure is tolerated", ackErr: errors.New("ack"), acks: 1},
		{name: "handler error nacks", handlerErr: errors.New("h"), nacks: 1},
		{name: "nack failure is tolerated", handlerErr: errors.New("h"), nackErr: errors.New("nack"), nacks: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeAck{ackErr: tc.ackErr, nackErr: tc.nackErr}
			settle(amqp.Delivery{Acknowledger: f, RoutingKey: "k"}, tc.handlerErr, "message")
			assert.Equal(t, tc.acks, f.acks)
			assert.Equal(t, tc.nacks, f.nacks)
		})
	}
}

func TestListener_Dispatch_UnknownRoutingKeyIsNacked(t *testing.T) {
	l := &Listener{}
	for _, nackErr := range []error{nil, errors.New("nack failed")} {
		f := &fakeAck{nackErr: nackErr}
		l.dispatch(context.Background(), &Handlers{}, amqp.Delivery{Acknowledger: f, RoutingKey: "nope"})
		assert.Equal(t, 1, f.nacks)
		assert.Zero(t, f.acks)
	}
}

// Without an Authorization header the middleware chain rejects the command; the sender
// waiting on ReplyTo must be told why, and the message goes to the dead letter exchange.
func TestListener_Dispatch_FailedCommandRepliesWithTheError(t *testing.T) {
	conn := newBrokerConn(t)
	ch, err := conn.Channel()
	require.NoError(t, err)
	t.Cleanup(func() { _ = ch.Close() })
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	replies, err := ch.Consume(q.Name, "", true, false, false, false, nil)
	require.NoError(t, err)

	l, _ := NewListener(conn)
	f := &fakeAck{}
	l.dispatch(context.Background(), &Handlers{}, amqp.Delivery{
		Acknowledger: f, RoutingKey: "cmd.customer.delete", ReplyTo: q.Name, CorrelationId: "corr-9", Body: []byte(`{"id":"x"}`),
	})

	assert.Equal(t, 1, f.nacks)
	select {
	case msg := <-replies:
		assert.Equal(t, "corr-9", msg.CorrelationId)
		assert.Contains(t, string(msg.Body), "missing Authorization header")
	case <-time.After(5 * time.Second):
		t.Fatal("no error reply received")
	}
}

func TestListener_ReplyError_ChannelAndPublishFailures(t *testing.T) {
	d := amqp.Delivery{ReplyTo: "q", CorrelationId: "c"}

	closed, err := dialBroker(sharedRabbitURL)
	require.NoError(t, err)
	require.NoError(t, closed.Close())
	(&Listener{conn: closed}).replyError(context.Background(), d, errors.New("e")) // channel cannot be opened

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	(&Listener{conn: newBrokerConn(t)}).replyError(ctx, d, errors.New("e")) // publish is refused
}
