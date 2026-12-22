package rabbitmq

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

const defaultRetryDelay = 5 * time.Second

// errManagerClosed is returned by Connect once Close has been called, so a reconnect that raced
// with Close cannot install (and leak) a fresh connection.
var errManagerClosed = errors.New("connection manager is closed")

// errSuperseded is returned by a reconnect that found, once its dial finished, that another
// Connect had already installed a newer connection: the fresh connection is closed instead of
// replacing the newer one.
var errSuperseded = errors.New("connection was replaced by another Connect")

type amqpDialFn func(url string) (*amqp.Connection, error)

type ConnectionManager struct {
	url           string
	conn          *amqp.Connection
	ch            *amqp.Channel
	mu            sync.RWMutex
	reconnectChan chan struct{}
	closed        bool
	ctx           context.Context
	cancel        context.CancelFunc
	dialFn        amqpDialFn
	// retryDelay is the pause between reconnect attempts.
	retryDelay time.Duration
	// wg tracks the connection watcher goroutines.
	wg sync.WaitGroup
}

func NewConnectionManager(url string, dialFn ...amqpDialFn) *ConnectionManager {
	ctx, cancel := context.WithCancel(context.Background())
	df := amqp.Dial
	if len(dialFn) > 0 {
		df = dialFn[0]
	}
	return &ConnectionManager{
		url:           url,
		reconnectChan: make(chan struct{}, 1),
		ctx:           ctx,
		cancel:        cancel,
		dialFn:        df,
		retryDelay:    defaultRetryDelay,
	}
}

// Connect dials the broker and installs the new connection and channel. The dial and channel
// open (network I/O) run outside m.mu so Close, GetConnection and GetChannel never wait for the
// dial timeout. Once the lock is re-taken, a manager closed in the meantime closes the fresh
// connection instead of installing it. A successful Connect supersedes a previous connection:
// the old channel and connection are closed (and the watcher of the old connection exits)
// rather than leaked, mirroring how pkg/rabbitmq's RPCClient replaces a stale connection.
func (m *ConnectionManager) Connect() error {
	return m.connect(nil)
}

// connect is Connect with an optional guard: when replacing is non-nil, the new connection is
// installed only if replacing is still the installed one, checked under the same lock that
// installs it. The reconnect loop uses it so an external Connect landing between the loop's
// staleness check and its dial cannot be overwritten (errSuperseded).
func (m *ConnectionManager) connect(replacing *amqp.Connection) error {
	if m.isClosed() {
		return errManagerClosed
	}

	conn, err := m.dialFn(m.url)
	if err != nil {
		return fmt.Errorf("failed to dial: %w", err)
	}

	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("failed to open channel: %w", err)
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = ch.Close()
		_ = conn.Close()
		return errManagerClosed
	}
	if replacing != nil && m.conn != replacing {
		m.mu.Unlock()
		_ = ch.Close()
		_ = conn.Close()
		return errSuperseded
	}
	oldCh, oldConn := m.ch, m.conn
	m.conn = conn
	m.ch = ch
	m.wg.Add(1)
	m.mu.Unlock()

	if oldCh != nil {
		_ = oldCh.Close()
	}
	if oldConn != nil {
		_ = oldConn.Close()
	}

	go m.handleReconnect(conn)

	return nil
}

// handleReconnect watches conn, the connection this call to Connect established. It takes the
// connection as an argument instead of reading m.conn, which a later Connect may replace.
func (m *ConnectionManager) handleReconnect(conn *amqp.Connection) {
	defer m.wg.Done()
	notifyClose := conn.NotifyClose(make(chan *amqp.Error))

	select {
	case <-m.ctx.Done():
		return
	case err := <-notifyClose:
		if err != nil {
			slog.Error("rabbitmq connection closed, attempting reconnect", "error", err)
			for {
				timer := time.NewTimer(m.retryDelay)
				select {
				case <-m.ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
				if m.isStale(conn) {
					return
				}
				connErr := m.connect(conn)
				if errors.Is(connErr, errSuperseded) {
					return
				}
				if connErr == nil {
					slog.Info("rabbitmq reconnected successfully")
					select {
					case m.reconnectChan <- struct{}{}:
					default:
					}
					return
				}
				slog.Error("rabbitmq reconnect failed, retrying...", "error", connErr)
			}
		}
	}
}

// isStale reports whether the watcher of conn has nothing left to do: the manager is closed or
// another Connect already installed a different connection.
func (m *ConnectionManager) isStale(conn *amqp.Connection) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.closed || m.conn != conn
}

func (m *ConnectionManager) isClosed() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.closed
}

func (m *ConnectionManager) GetConnection() *amqp.Connection {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.conn
}

func (m *ConnectionManager) GetChannel() *amqp.Channel {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.ch
}

func (m *ConnectionManager) ReconnectNotify() <-chan struct{} {
	return m.reconnectChan
}

func (m *ConnectionManager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	m.cancel()
	if m.ch != nil {
		_ = m.ch.Close()
	}
	if m.conn != nil {
		return m.conn.Close()
	}
	return nil
}
