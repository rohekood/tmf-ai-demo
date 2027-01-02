package rabbitmq

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	rabbitContainer "github.com/testcontainers/testcontainers-go/modules/rabbitmq"

	"tmf/services/party-management/internal/domain"
)

// These tests need a broker whose topology they can freely create and destroy,
// so they get their own RabbitMQ container instead of the shared one (whose
// exchanges and queues other tests rely on).

const eventQueue = "party.events"

var (
	topoOnce      sync.Once
	topoContainer *rabbitContainer.RabbitMQContainer
	topoURL       string
	topoErr       error
)

// terminateTopologyBroker removes the container started by topologyBroker.
func terminateTopologyBroker(ctx context.Context) {
	if topoContainer != nil {
		_ = topoContainer.Terminate(ctx)
	}
}

// topologyBroker returns the URL of a clean broker: every exchange and queue
// the listener uses is deleted first.
func topologyBroker(t *testing.T) string {
	t.Helper()
	topoOnce.Do(func() {
		topoContainer, topoErr = runRabbitContainer(context.Background())
		if topoErr == nil {
			topoURL, topoErr = topoContainer.AmqpURL(context.Background())
			if topoErr == nil {
				if e := awaitBroker(topoURL, brokerReadyTimeout); e != nil {
					topoErr = fmt.Errorf("rabbitmq container started but the broker is not ready: %w", e)
				}
			}
		}
	})
	if topoErr != nil {
		t.Skipf("Skipping test: RabbitMQ container unavailable: %v", topoErr)
	}

	conn := dialTopology(t)
	ch, err := conn.Channel()
	require.NoError(t, err)
	for _, q := range []string{DeadLetterQueue, PartyQueue, eventQueue} {
		_, err := ch.QueueDelete(q, false, false, false)
		require.NoError(t, err)
	}
	for _, e := range []string{CommandExchange, EventExchange, DeadLetterExchange} {
		require.NoError(t, ch.ExchangeDelete(e, false, false))
	}
	return topoURL
}

func dialTopology(t *testing.T) *amqp.Connection {
	t.Helper()
	conn, err := amqp.Dial(topoURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// declare creates the named exchanges (kind inferred from the constants) and
// durable queues on a throw-away channel.
func declare(t *testing.T, exchanges []string, queues []string) {
	t.Helper()
	ch, err := dialTopology(t).Channel()
	require.NoError(t, err)
	kinds := map[string]string{CommandExchange: "topic", EventExchange: "topic", DeadLetterExchange: "fanout"}
	for _, e := range exchanges {
		require.NoError(t, ch.ExchangeDeclare(e, kinds[e], true, false, false, false, nil))
	}
	for _, q := range queues {
		_, err := ch.QueueDeclare(q, true, false, false, false, nil)
		require.NoError(t, err)
	}
}

func startListener(t *testing.T, autoDeclare bool, h *Handlers) error {
	t.Helper()
	l, err := NewListener(dialTopology(t), autoDeclare)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return l.Start(ctx, h)
}

func TestListener_Start_PassiveTopologyErrors(t *testing.T) {
	tests := []struct {
		name      string
		exchanges []string
		queues    []string
		wantErr   string
	}{
		{"dead letter queue missing", nil, nil, "failed to declare DLQ"},
		// Binding the DLQ to a missing DLX only warns; the channel is then closed by
		// the broker, so the next declaration is what fails.
		{"dead letter exchange missing", nil, []string{DeadLetterQueue}, "failed to declare queue"},
		{"command queue missing", []string{DeadLetterExchange}, []string{DeadLetterQueue}, "failed to declare queue"},
		{"command exchange missing", []string{DeadLetterExchange}, []string{DeadLetterQueue, PartyQueue}, "failed to bind command queue"},
		{"event queue missing", []string{DeadLetterExchange, CommandExchange}, []string{DeadLetterQueue, PartyQueue}, "failed to declare event queue"},
		{"event exchange missing", []string{DeadLetterExchange, CommandExchange}, []string{DeadLetterQueue, PartyQueue, eventQueue}, "failed to bind event queue"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			topologyBroker(t)
			declare(t, tt.exchanges, tt.queues)

			err := startListener(t, false, &Handlers{})

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// exclusiveConsumer holds an exclusive consumer on queue so the listener's own
// consume is refused by the broker.
func exclusiveConsumer(t *testing.T, queue string) {
	t.Helper()
	ch, err := dialTopology(t).Channel()
	require.NoError(t, err)
	_, err = ch.Consume(queue, "", true, true, false, false, nil)
	require.NoError(t, err)
}

func TestListener_Start_ConsumeErrors(t *testing.T) {
	tests := []struct {
		queue   string
		wantErr string
	}{
		{PartyQueue, "failed to consume commands"},
		{eventQueue, "failed to consume events"},
	}
	for _, tt := range tests {
		t.Run(tt.queue, func(t *testing.T) {
			topologyBroker(t)
			declare(t, []string{DeadLetterExchange, CommandExchange, EventExchange}, []string{DeadLetterQueue, PartyQueue, eventQueue})
			exclusiveConsumer(t, tt.queue)

			err := startListener(t, false, &Handlers{})

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestListener_Start_AutoDeclareErrors(t *testing.T) {
	// Pre-declaring with incompatible properties makes the broker refuse the
	// listener's own (idempotent) declaration.
	tests := []struct {
		name    string
		setup   func(t *testing.T, ch *amqp.Channel)
		wantErr string
	}{
		{"exchange kind conflict", func(t *testing.T, ch *amqp.Channel) {
			require.NoError(t, ch.ExchangeDeclare(CommandExchange, "direct", true, false, false, false, nil))
		}, "failed to declare exchange " + CommandExchange},
		{"dead letter queue conflict", func(t *testing.T, ch *amqp.Channel) {
			_, err := ch.QueueDeclare(DeadLetterQueue, false, false, false, false, nil)
			require.NoError(t, err)
		}, "failed to declare DLQ"},
		{"command queue conflict", func(t *testing.T, ch *amqp.Channel) {
			_, err := ch.QueueDeclare(PartyQueue, true, false, false, false, nil) // no dead-letter argument
			require.NoError(t, err)
		}, "failed to declare queue"},
		{"event queue conflict", func(t *testing.T, ch *amqp.Channel) {
			_, err := ch.QueueDeclare(eventQueue, false, false, false, false, nil)
			require.NoError(t, err)
		}, "failed to declare event queue"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			topologyBroker(t)
			ch, err := dialTopology(t).Channel()
			require.NoError(t, err)
			tt.setup(t, ch)

			err = startListener(t, true, &Handlers{})

			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

// startAutoDeclared runs a listener that creates the whole topology and returns
// once both consumers are attached.
func startAutoDeclared(t *testing.T, h *Handlers) {
	t.Helper()
	topologyBroker(t)

	l, err := NewListener(dialTopology(t), true)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- l.Start(ctx, h) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Error("listener did not stop")
		}
	})

	require.Eventually(t, func() bool {
		ch, err := dialTopology(t).Channel()
		if err != nil {
			return false
		}
		cmd, err1 := ch.QueueDeclarePassive(PartyQueue, true, false, false, false, nil)
		ch2, _ := dialTopology(t).Channel()
		ev, err2 := ch2.QueueDeclarePassive(eventQueue, true, false, false, false, nil)
		return err1 == nil && err2 == nil && cmd.Consumers == 1 && ev.Consumers == 1
	}, 15*time.Second, 100*time.Millisecond)
}

func publish(t *testing.T, exchange, key string, msg amqp.Publishing) {
	t.Helper()
	ch, err := dialTopology(t).Channel()
	require.NoError(t, err)
	require.NoError(t, ch.PublishWithContext(context.Background(), exchange, key, false, false, msg))
}

// nextMessage waits for a message on queue.
func nextMessage(t *testing.T, queue string) amqp.Delivery {
	t.Helper()
	ch, err := dialTopology(t).Channel()
	require.NoError(t, err)
	var d amqp.Delivery
	require.Eventually(t, func() bool {
		var ok bool
		d, ok, err = ch.Get(queue, true)
		return err == nil && ok
	}, 10*time.Second, 50*time.Millisecond)
	return d
}

func TestListener_Start_AutoDeclareCreatesTopologyAndRoutesMessages(t *testing.T) {
	repo := new(MockRepository)
	h := NewHandlers(repo, nil, nil, &NoOpTransactionManager{})
	startAutoDeclared(t, h)

	t.Run("customer created event reaches the handler", func(t *testing.T) {
		called := make(chan struct{}, 1)
		repo.On("GetParty", testifymock.Anything, "p-evt").Run(func(testifymock.Arguments) { called <- struct{}{} }).
			Return(nil, domain.ErrNotFound).Once()
		publish(t, EventExchange, EvtCustomerCreated, amqp.Publishing{Body: []byte(`{"id":"c-1","partyId":"p-evt"}`)})
		waitSignal(t, called)
	})

	t.Run("event with an unknown routing key is ignored", func(t *testing.T) {
		ch, err := dialTopology(t).Channel()
		require.NoError(t, err)
		require.NoError(t, ch.QueueBind(eventQueue, "evt.other", EventExchange, false, nil))
		publish(t, EventExchange, "evt.other", amqp.Publishing{Body: []byte(`{}`)})
		require.Eventually(t, func() bool {
			ch, err := dialTopology(t).Channel()
			if err != nil {
				return false
			}
			q, err := ch.QueueDeclarePassive(eventQueue, true, false, false, false, nil)
			return err == nil && q.Messages == 0
		}, 10*time.Second, 50*time.Millisecond)
	})

	t.Run("failing event is dead-lettered through the auto-declared event queue", func(t *testing.T) {
		publish(t, EventExchange, EvtCustomerCreated, amqp.Publishing{Body: []byte(`{bad-json}`), MessageId: "dl-evt"})
		d := nextMessage(t, DeadLetterQueue)
		assert.Equal(t, "dl-evt", d.MessageId)
	})

	t.Run("failing command without ReplyTo is dead-lettered", func(t *testing.T) {
		publish(t, CommandExchange, CmdPartyCreate, amqp.Publishing{
			Headers: authedHeaders(), Body: []byte(`{bad-json}`), MessageId: "dl-1",
		})
		d := nextMessage(t, DeadLetterQueue)
		assert.Equal(t, "dl-1", d.MessageId)
	})

	t.Run("command with an unbound-in-code routing key is dead-lettered", func(t *testing.T) {
		ch, err := dialTopology(t).Channel()
		require.NoError(t, err)
		require.NoError(t, ch.QueueBind(PartyQueue, "unknown.command", CommandExchange, false, nil))
		publish(t, CommandExchange, "unknown.command", amqp.Publishing{Headers: authedHeaders(), Body: []byte(`{}`), MessageId: "dl-2"})
		d := nextMessage(t, DeadLetterQueue)
		assert.Equal(t, "dl-2", d.MessageId)
	})

	t.Run("failing command with ReplyTo answers the caller", func(t *testing.T) {
		ch, err := dialTopology(t).Channel()
		require.NoError(t, err)
		reply, err := ch.QueueDeclare("", false, true, false, false, nil)
		require.NoError(t, err)
		publish(t, CommandExchange, CmdPartyCreate, amqp.Publishing{
			Headers: authedHeaders(), Body: []byte(`{bad-json}`), ReplyTo: reply.Name, CorrelationId: "corr-1",
		})
		d := nextMessage(t, reply.Name)
		assert.Equal(t, "corr-1", d.CorrelationId)
		assert.JSONEq(t, `{"error":"invalid payload","code":"INVALID_INPUT"}`, string(d.Body))
	})

	t.Run("successful command is handled and acked", func(t *testing.T) {
		called := make(chan struct{}, 1)
		repo.On("SearchParties", testifymock.Anything, testifymock.Anything).Run(func(testifymock.Arguments) { called <- struct{}{} }).
			Return([]domain.Party{}, nil).Once()
		publish(t, CommandExchange, QueryPartySearch, amqp.Publishing{Headers: authedHeaders(), Body: []byte(`{}`)})
		waitSignal(t, called)
	})
}

func waitSignal(t *testing.T, c <-chan struct{}) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(10 * time.Second):
		t.Fatal("handler was not invoked")
	}
}

// A broker that drops the connection closes both delivery channels; Start must
// report it and stop, not spin on the closed channels dispatching empty
// deliveries (an unknown routing key "" and a nack that cannot be sent).
func TestListener_Start_ReturnsWhenBrokerConnectionIsLost(t *testing.T) {
	topologyBroker(t)
	conn := dialTopology(t)
	l, err := NewListener(conn, true)
	require.NoError(t, err)

	errc := make(chan error, 1)
	go func() { errc <- l.Start(context.Background(), &Handlers{}) }()

	// Start has declared the topology and is consuming once its queues exist and are bound.
	require.Eventually(t, func() bool {
		ch, err := dialTopology(t).Channel()
		if err != nil {
			return false
		}
		q, err := ch.QueueDeclarePassive(eventQueue, true, false, false, false, nil)
		return err == nil && q.Consumers == 1
	}, 10*time.Second, 50*time.Millisecond)
	require.NoError(t, conn.Close())

	select {
	case err := <-errc:
		require.Error(t, err)
		assert.Contains(t, err.Error(), "delivery channel closed")
	case <-time.After(10 * time.Second):
		t.Fatal("Start kept running after the connection closed")
	}
}

// The two consumers fail independently (a queue deleted while the connection stays
// open), so each closed channel is reported by name.
func TestListener_Start_ReturnsWhenAQueueIsDeleted(t *testing.T) {
	for _, tt := range []struct{ queue, want string }{
		{PartyQueue, "command delivery channel closed"},
		{eventQueue, "event delivery channel closed"},
	} {
		t.Run(tt.queue, func(t *testing.T) {
			topologyBroker(t)
			l, err := NewListener(dialTopology(t), true)
			require.NoError(t, err)
			errc := make(chan error, 1)
			go func() { errc <- l.Start(context.Background(), &Handlers{}) }()

			require.Eventually(t, func() bool {
				ch, err := dialTopology(t).Channel()
				if err != nil {
					return false
				}
				q, err := ch.QueueDeclarePassive(tt.queue, true, false, false, false, nil)
				return err == nil && q.Consumers == 1
			}, 10*time.Second, 50*time.Millisecond)
			ch, err := dialTopology(t).Channel()
			require.NoError(t, err)
			_, err = ch.QueueDelete(tt.queue, false, false, false)
			require.NoError(t, err)

			select {
			case err := <-errc:
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.want)
			case <-time.After(10 * time.Second):
				t.Fatal("Start kept running after its queue was deleted")
			}
		})
	}
}
