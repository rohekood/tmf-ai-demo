package rabbitmq

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// DialNamed is amqp.Dial with the connection_name client property set, the label the RabbitMQ
// management UI lists, so a service's connections can be told apart.
func DialNamed(url, name string) (*amqp.Connection, error) {
	props := amqp.NewConnectionProperties()
	props.SetClientConnectionName(name)
	return amqp.DialConfig(url, amqp.Config{Properties: props})
}

// NewNamedPublisher is NewPublisher with the connection_name client property set on the
// publisher's own connection, including the connections it redials after a loss.
func NewNamedPublisher(url, name string) (Publisher, error) {
	return newPublisher(func(u string) (*amqp.Connection, error) { return DialNamed(u, name) }, url)
}

// Default reconnect backoff: the pause before the first attempt, doubling up to the cap. The
// first pause is never shorter than 2s (the fixed delay this replaced), so a struggling broker
// is never redialled faster than before.
const (
	defaultSuperviseRetryMin = 2 * time.Second
	defaultSuperviseRetryMax = 30 * time.Second
	// A connection must stay up this long before the backoff restarts from its first step.
	defaultSuperviseStableAfter = defaultSuperviseRetryMax
)

// ExponentialBackoff returns a backoff func (attempt counts from 0) that pauses base, 2*base,
// 4*base, ... capped at max, with the pause jittered into [d, 1.5d] so services that lost the
// same broker do not redial in lockstep and no pause is shorter than base. jitter returns a value in [0, 1); nil uses math/rand.
func ExponentialBackoff(base, max time.Duration, jitter func() float64) func(attempt int) time.Duration {
	if jitter == nil {
		jitter = rand.Float64
	}
	return func(attempt int) time.Duration {
		d := max
		// The shift is bounded so it cannot overflow before the cap applies.
		if attempt < 32 && base<<uint(attempt) > 0 && base<<uint(attempt) < max {
			d = base << uint(attempt)
		}
		return d + time.Duration(jitter()*float64(d/2))
	}
}

// SetupFunc builds everything a service runs on one AMQP connection: consumers, a listener.
//
// ctx ends when the connection is lost or the Supervisor is closed; a blocking listener should
// run on it. stop releases what setup created (it may be nil) and is called before the next
// SetupFunc call and on Close. fail reports a failure of the running setup: it is ignored when
// the connection is already gone (the Supervisor is rebuilding it) and otherwise delivered on
// Supervisor.Err, because a listener that stops on a healthy connection (missing topology, for
// example) is a real failure the process must exit on.
type SetupFunc func(ctx context.Context, conn *amqp.Connection, fail func(error)) (stop func(), err error)

// SuperviseOption configures Supervise.
type SuperviseOption func(*Supervisor)

// WithSuperviseRetryDelay sets a fixed pause between attempts to re-establish the connection.
func WithSuperviseRetryDelay(d time.Duration) SuperviseOption {
	return WithSuperviseBackoff(func(int) time.Duration { return d })
}

// WithSuperviseBackoff sets the pause before reconnect attempt n (counting from 0 after each
// connection loss that did not follow a stable connection, see WithSuperviseStableAfter). The
// default is ExponentialBackoff(2s, 30s, nil).
func WithSuperviseBackoff(backoff func(attempt int) time.Duration) SuperviseOption {
	return func(s *Supervisor) { s.backoff = backoff }
}

// WithSuperviseStableAfter sets how long a connection must have stayed up before its loss
// restarts the backoff from attempt 0. A connection lost sooner (a broker that accepts and then
// drops) continues the escalating sequence. The default is 30s.
func WithSuperviseStableAfter(d time.Duration) SuperviseOption {
	return func(s *Supervisor) { s.stableAfter = d }
}

// Supervisor keeps a service's consumers alive across broker connection losses. The shared
// Consumer (and a hand-written listener) ends silently when its connection drops and never
// resubscribes; the Supervisor notices the loss, redials and runs the SetupFunc again on the
// fresh connection until it is closed.
type Supervisor struct {
	redial  func() (*amqp.Connection, error)
	setup   SetupFunc
	backoff func(attempt int) time.Duration

	stableAfter time.Duration

	conn atomic.Pointer[amqp.Connection]
	stop func() // stops the current setup; only the constructor and the watcher goroutine touch it

	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	errCh     chan error
	closeOnce sync.Once
	closeErr  error
}

// Supervise runs setup on conn and keeps doing so on fresh connections from redial whenever the
// current one is lost, until Close. conn is the already-dialled initial connection; the
// Supervisor owns it once Supervise succeeds (Close closes it), the caller keeps ownership when
// Supervise returns an error.
func Supervise(conn *amqp.Connection, redial func() (*amqp.Connection, error), setup SetupFunc, opts ...SuperviseOption) (*Supervisor, error) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &Supervisor{
		redial:      redial,
		setup:       setup,
		backoff:     ExponentialBackoff(defaultSuperviseRetryMin, defaultSuperviseRetryMax, nil),
		ctx:         ctx,
		stableAfter: defaultSuperviseStableAfter,
		cancel:      cancel,
		errCh:       make(chan error, 1),
	}
	for _, opt := range opts {
		opt(s)
	}
	if err := s.install(conn); err != nil {
		cancel()
		return nil, err
	}
	s.wg.Add(1)
	go s.watch(conn)
	return s, nil
}

// Conn returns the current connection (a closed one while the Supervisor is reconnecting).
func (s *Supervisor) Conn() *amqp.Connection { return s.conn.Load() }

// ConsumersHealthy reports whether every consumer created on the current connection is still
// receiving deliveries. It is false only when the connection is open and a consumer's delivery
// stream ended without Close (the broker cancelled it, for example because its queue was
// deleted, or closed its channel on a protocol error): the consumer is dead, nothing
// resubscribes it, and only a restart brings it back.
//
// It deliberately looks at liveness of the consume loop, never at delivery age: an idle queue
// delivers nothing for hours and must not look stalled. A closed connection reports true here
// because that state is already reported by Conn and the Supervisor is rebuilding the consumers;
// failing a liveness probe during a broker outage would restart every pod on a dependency fault.
// A handler that hangs is bounded by WithMessageTimeout, not by this signal.
func (s *Supervisor) ConsumersHealthy() bool {
	conn := s.conn.Load()
	if conn == nil || conn.IsClosed() {
		return true
	}
	return !consumersStopped(conn)
}

// Err delivers a failure of the running setup on a healthy connection; the process should exit
// with it. Connection losses are handled internally and never appear here.
func (s *Supervisor) Err() <-chan error { return s.errCh }

// Close stops the supervision, stops the running setup and closes the current connection. An
// already-closed connection is not an error. It is safe to call more than once.
func (s *Supervisor) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		s.wg.Wait()
		if s.stop != nil {
			s.stop()
		}
		// A deadline, like Publisher.Close: a graceful close on a stalled broker connection
		// would otherwise wait for a close-ok that never arrives.
		if err := s.conn.Load().CloseDeadline(time.Now().Add(closeTimeout)); !errors.Is(err, amqp.ErrClosed) {
			s.closeErr = err
		}
	})
	return s.closeErr
}

// install runs setup on conn and, when it succeeds, makes conn the current connection.
func (s *Supervisor) install(conn *amqp.Connection) error {
	if err := s.ctx.Err(); err != nil {
		// Closed while a redial was in flight: the select in dial may still hand over its result.
		return err
	}
	ctx, cancel := context.WithCancel(s.ctx)
	stop, err := s.setup(ctx, conn, func(err error) { s.fail(conn, err) })
	if err != nil {
		cancel()
		if stop != nil {
			stop()
		}
		return err
	}
	s.stop = func() {
		cancel()
		if stop != nil {
			stop()
		}
	}
	s.conn.Store(conn)
	return nil
}

func (s *Supervisor) fail(conn *amqp.Connection, err error) {
	if conn.IsClosed() || s.ctx.Err() != nil {
		return
	}
	select {
	case s.errCh <- err:
	default:
	}
}

// watch waits for conn to be lost, tears the setup down and rebuilds it on a fresh connection,
// over and over until the Supervisor is closed.
func (s *Supervisor) watch(conn *amqp.Connection) {
	defer s.wg.Done()
	attempt := 0
	upSince := time.Now()
	for {
		var closeErr *amqp.Error
		select {
		case <-s.ctx.Done():
			return
		case closeErr = <-conn.NotifyClose(make(chan *amqp.Error, 1)):
		}
		slog.Error("rabbitmq connection lost, rebuilding consumers on a new connection", "error", closeErr)
		s.stop()
		s.stop = nil
		forgetConsumers(conn)
		if time.Since(upSince) >= s.stableAfter {
			attempt = 0
		}
		if conn, attempt = s.reconnect(attempt); conn == nil {
			return
		}
		upSince = time.Now()
		slog.Info("rabbitmq reconnected, consumers restarted")
	}
}

// reconnect dials and sets up until one attempt succeeds; nil when the Supervisor was closed
// first. The pause between attempts follows the backoff from attempt start; the attempt the
// next pause would use is returned so the caller can continue the sequence when the new
// connection is lost before it proved stable.
func (s *Supervisor) reconnect(start int) (*amqp.Connection, int) {
	for attempt := start; ; attempt++ {
		timer := time.NewTimer(s.backoff(attempt))
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return nil, attempt
		case <-timer.C:
		}
		fresh, err := s.dial()
		if err != nil {
			if s.ctx.Err() != nil {
				return nil, attempt // closed while dialling
			}
			slog.Warn("rabbitmq redial failed, retrying", "error", err)
			continue
		}
		if err := s.install(fresh); err != nil {
			slog.Warn("rebuilding consumers on the new connection failed, retrying", "error", err)
			_ = fresh.Close()
			continue
		}
		return fresh, attempt + 1
	}
}

// dial runs redial so that Close is not held up by it: amqp.Dial has no context, and a
// black-holed broker address blocks for the dial timeout. When the Supervisor is closed first,
// dial returns at once and a helper closes the connection of the dial still in flight when it ends.
//
// redial must be bounded (amqp.Dial's 30s default dial timeout qualifies): the helper lives until
// redial returns, so a redial that can block forever leaks that goroutine and its connection on
// every Close during a redial. TestSupervise_AbandonedRedialsDoNotLeakGoroutines guards this.
func (s *Supervisor) dial() (*amqp.Connection, error) {
	type result struct {
		conn *amqp.Connection
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		conn, err := s.redial()
		ch <- result{conn, err}
	}()
	select {
	case r := <-ch:
		return r.conn, r.err
	case <-s.ctx.Done():
		go func() {
			if r := <-ch; r.conn != nil {
				_ = r.conn.Close()
			}
		}()
		return nil, s.ctx.Err()
	}
}
