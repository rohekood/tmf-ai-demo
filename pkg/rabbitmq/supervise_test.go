package rabbitmq_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tcRabbitmq "github.com/testcontainers/testcontainers-go/modules/rabbitmq"

	"tmf/pkg/rabbitmq"
)

// ownedBroker starts a broker only this test uses, so killing its connections cannot disturb
// any other test (the package's shared broker serves all of them).
func ownedBroker(t *testing.T) (*tcRabbitmq.RabbitMQContainer, string) {
	t.Helper()
	ctx := context.Background()
	rmq, err := tcRabbitmq.Run(ctx, "rabbitmq:3.12-management",
		tcRabbitmq.WithAdminUsername("guest"), tcRabbitmq.WithAdminPassword("guest"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rmq.Terminate(ctx) })
	url, err := rmq.AmqpURL(ctx)
	require.NoError(t, err)
	return rmq, url
}

// brokerConnectionNames lists the connection_name of every connection the broker holds.
func brokerConnectionNames(t *testing.T, rmq *tcRabbitmq.RabbitMQContainer) []string {
	t.Helper()
	base, err := rmq.PortEndpoint(context.Background(), "15672/tcp", "http")
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodGet, base+"/api/connections", nil)
	require.NoError(t, err)
	req.SetBasicAuth("guest", "guest")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var conns []struct {
		Props map[string]any `json:"client_properties"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&conns))
	var names []string
	for _, c := range conns {
		if n, ok := c.Props["connection_name"].(string); ok {
			names = append(names, n)
		}
	}
	return names
}

func TestDialNamed_And_NamedPublisher_SetConnectionName(t *testing.T) {
	rmq, url := ownedBroker(t)

	conn, err := rabbitmq.DialNamed(url, "tmf-test-dialed")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	assert.Equal(t, "tmf-test-dialed", conn.Config.Properties["connection_name"])

	_, err = rabbitmq.DialNamed(unconnectedURL, "x")
	require.Error(t, err)

	pub, err := rabbitmq.NewNamedPublisher(url, "tmf-test-publisher")
	require.NoError(t, err)
	t.Cleanup(func() { _ = pub.Close() })
	require.Eventually(t, func() bool {
		return contains(brokerConnectionNames(t, rmq), "tmf-test-publisher")
	}, 15*time.Second, 200*time.Millisecond, "the publisher's own connection carries its name")
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// The production failure: the broker drops the service's connection. The supervisor redials
// (retrying failed dials and failed setups) and the consumer it rebuilds receives messages again.
func TestSupervise_RebuildsConsumersAfterBrokerConnectionLoss(t *testing.T) {
	rmq, url := ownedBroker(t)
	ex, q := uniq("ex.sup"), uniq("q.sup")

	received := make(chan string, 8)
	var setups, stops, redials atomic.Int32
	var failRedials atomic.Int32
	failRedials.Store(1) // the first redial is refused
	var failSetups atomic.Int32
	failSetups.Store(1) // the first setup on a fresh connection fails

	setup := func(ctx context.Context, conn *amqp.Connection, fail func(error)) (func(), error) {
		if setups.Add(1) > 1 && failSetups.Add(-1) >= 0 {
			return nil, errors.New("setup refused")
		}
		c, err := rabbitmq.NewConsumerWithConnection(conn, ex, q)
		if err != nil {
			return nil, err
		}
		err = c.Subscribe("evt.#", func(_ context.Context, p []byte) error {
			received <- string(p)
			return nil
		})
		if err != nil {
			_ = c.Close()
			return nil, err
		}
		return func() { stops.Add(1); _ = c.Close() }, nil
	}
	redial := func() (*amqp.Connection, error) {
		redials.Add(1)
		if failRedials.Add(-1) >= 0 {
			return nil, errors.New("dial refused")
		}
		return rabbitmq.DialNamed(url, "tmf-test-supervised")
	}

	conn, err := rabbitmq.DialNamed(url, "tmf-test-supervised")
	require.NoError(t, err)
	sup, err := rabbitmq.Supervise(conn, redial, setup, rabbitmq.WithSuperviseRetryDelay(20*time.Millisecond))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sup.Close() })
	require.Same(t, conn, sup.Conn())

	pub, err := rabbitmq.NewPublisher(url)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pub.Close() })
	roundTrip := func(msg string) {
		t.Helper()
		require.Eventually(t, func() bool {
			if err := pub.Publish(context.Background(), ex, "evt.x", msg); err != nil {
				return false
			}
			select {
			case got := <-received:
				return got == `"`+msg+`"`
			case <-time.After(500 * time.Millisecond):
				return false
			}
		}, 30*time.Second, 100*time.Millisecond)
	}
	roundTrip("before")

	code, _, err := rmq.Exec(context.Background(), []string{"rabbitmqctl", "close_all_connections", "test"})
	require.NoError(t, err)
	require.Equal(t, 0, code)

	require.Eventually(t, func() bool {
		c := sup.Conn()
		return c != conn && !c.IsClosed() && setups.Load() >= 3
	}, 30*time.Second, 50*time.Millisecond, "the supervisor must install a fresh connection")
	assert.GreaterOrEqual(t, redials.Load(), int32(3), "refused dial and refused setup are retried")
	assert.GreaterOrEqual(t, stops.Load(), int32(1), "the setup on the lost connection is stopped")
	roundTrip("after")
	require.Eventually(t, func() bool {
		return contains(brokerConnectionNames(t, rmq), "tmf-test-supervised")
	}, 15*time.Second, 200*time.Millisecond, "the redialled connection keeps its name")
	assert.Empty(t, sup.Err(), "a connection loss is not a fatal error")
}

func TestSupervise_InitialSetupFailureIsReturnedAndStopped(t *testing.T) {
	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	var stopped bool
	boom := errors.New("boom")
	_, err = rabbitmq.Supervise(conn, nil, func(ctx context.Context, _ *amqp.Connection, _ func(error)) (func(), error) {
		return func() { stopped = true }, boom
	})
	require.ErrorIs(t, err, boom)
	assert.True(t, stopped, "a setup that fails still gets to release what it built")
	assert.False(t, conn.IsClosed(), "the caller keeps ownership of the connection on error")

	_, err = rabbitmq.Supervise(conn, nil, func(context.Context, *amqp.Connection, func(error)) (func(), error) {
		return nil, boom
	})
	require.ErrorIs(t, err, boom)
}

// A failure on a healthy connection reaches Err; once the connection is gone or the supervisor
// closed, the same report is ignored (the supervisor is rebuilding, or shutting down).
func TestSupervise_FailIsReportedOnlyOnAHealthyConnection(t *testing.T) {
	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	var fail func(error)
	var setupCtx context.Context
	var mu sync.Mutex
	sup, err := rabbitmq.Supervise(conn,
		func() (*amqp.Connection, error) { return nil, errors.New("down") },
		func(ctx context.Context, _ *amqp.Connection, f func(error)) (func(), error) {
			mu.Lock()
			defer mu.Unlock()
			fail, setupCtx = f, ctx
			return nil, nil // a nil stop is allowed
		},
		rabbitmq.WithSuperviseRetryDelay(10*time.Millisecond))
	require.NoError(t, err)

	first := errors.New("listener failed")
	fail(first)
	fail(errors.New("second report is dropped while the first is pending"))
	require.Equal(t, first, <-sup.Err())

	// The connection is lost: its failure is not fatal, and the setup context ends.
	require.NoError(t, conn.Close())
	fail(errors.New("caused by the connection loss"))
	select {
	case err := <-sup.Err():
		t.Fatalf("a failure on a lost connection must not be reported: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	require.Eventually(t, func() bool { return setupCtx.Err() != nil }, 5*time.Second, 10*time.Millisecond)

	require.NoError(t, sup.Close())
	fail(errors.New("after close"))
	assert.Empty(t, sup.Err())
	require.NoError(t, sup.Close(), "Close is idempotent")
}

// Close while the supervisor waits to retry ends it promptly, and a fresh connection that
// arrives after Close is not leaked into use.
func TestSupervise_CloseEndsAReconnectInProgress(t *testing.T) {
	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	var stops atomic.Int32
	sup, err := rabbitmq.Supervise(conn,
		func() (*amqp.Connection, error) { return nil, errors.New("down") },
		func(context.Context, *amqp.Connection, func(error)) (func(), error) {
			return func() { stops.Add(1) }, nil
		},
		rabbitmq.WithSuperviseRetryDelay(time.Hour))
	require.NoError(t, err)

	require.NoError(t, conn.Close()) // lost: the watcher stops the setup and waits an hour to retry
	require.Eventually(t, func() bool { return stops.Load() == 1 }, 5*time.Second, 10*time.Millisecond)

	done := make(chan error, 1)
	go func() { done <- sup.Close() }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not interrupt the retry wait")
	}
	assert.Equal(t, int32(1), stops.Load(), "the setup that was already stopped is not stopped again")
}

func TestSupervise_DefaultRetryDelayIsUsed(t *testing.T) {
	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	sup, err := rabbitmq.Supervise(conn, nil,
		func(context.Context, *amqp.Connection, func(error)) (func(), error) { return nil, nil })
	require.NoError(t, err)
	require.NoError(t, sup.Close())
}

// Close must not wait for a redial that is stuck (a black-holed broker address blocks amqp.Dial
// for its dial timeout). The connection the stuck redial finally returns is closed, not leaked.
func TestSupervise_CloseDoesNotWaitForABlockedRedial(t *testing.T) {
	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	entered := make(chan struct{})
	release := make(chan struct{})
	late, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = late.Close() })

	sup, err := rabbitmq.Supervise(conn,
		func() (*amqp.Connection, error) {
			close(entered)
			<-release
			return late, nil
		},
		func(context.Context, *amqp.Connection, func(error)) (func(), error) { return nil, nil },
		rabbitmq.WithSuperviseRetryDelay(time.Millisecond))
	require.NoError(t, err)

	require.NoError(t, conn.Close()) // lost: the watcher redials and blocks inside redial
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("redial was not attempted")
	}

	done := make(chan error, 1)
	go func() { done <- sup.Close() }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited for the blocked redial")
	}

	close(release)
	require.Eventually(t, late.IsClosed, 5*time.Second, 10*time.Millisecond,
		"the connection a blocked redial returns after Close is closed")
}

// backoffAttempts runs a supervisor whose first two redials fail and whose later ones succeed,
// loses the connection twice and returns the attempt numbers the backoff was asked for.
func backoffAttempts(t *testing.T, stableAfter time.Duration, upFor time.Duration) []int {
	t.Helper()
	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	var mu sync.Mutex
	var attempts []int
	var redials atomic.Int32
	sup, err := rabbitmq.Supervise(conn,
		func() (*amqp.Connection, error) {
			if redials.Add(1) <= 2 {
				return nil, errors.New("down")
			}
			return amqp.Dial(amqpURL)
		},
		func(context.Context, *amqp.Connection, func(error)) (func(), error) { return nil, nil },
		rabbitmq.WithSuperviseStableAfter(stableAfter),
		rabbitmq.WithSuperviseBackoff(func(n int) time.Duration {
			mu.Lock()
			defer mu.Unlock()
			attempts = append(attempts, n)
			return time.Millisecond
		}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sup.Close() })

	require.NoError(t, conn.Close())
	// The third redial succeeds; wait until its connection is the supervised one.
	require.Eventually(t, func() bool { return redials.Load() == 3 && sup.Conn() != conn }, 10*time.Second, 10*time.Millisecond)
	time.Sleep(upFor)
	require.NoError(t, sup.Conn().Close()) // a second loss
	require.Eventually(t, func() bool { return redials.Load() == 4 }, 10*time.Second, 10*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	return append([]int(nil), attempts...)
}

// A connection that stayed up past the stable threshold restarts the backoff from attempt 0.
func TestSupervise_BackoffRestartsAfterAStableConnectionIsLost(t *testing.T) {
	assert.Equal(t, []int{0, 1, 2, 0}, backoffAttempts(t, 50*time.Millisecond, 100*time.Millisecond))
}

// A connection lost right after setup (a broker that accepts and then drops) continues the
// escalating sequence instead of redialling at the first, shortest pause forever.
func TestSupervise_BackoffContinuesWhenTheNewConnectionDiesImmediately(t *testing.T) {
	assert.Equal(t, []int{0, 1, 2, 3}, backoffAttempts(t, time.Hour, 0))
}

// Close racing a redial that already returned: install refuses to set up on a cancelled context.
func TestSupervise_InstallRefusesAfterClose(t *testing.T) {
	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	var setups atomic.Int32
	sup, err := rabbitmq.Supervise(conn, nil,
		func(context.Context, *amqp.Connection, func(error)) (func(), error) { setups.Add(1); return nil, nil })
	require.NoError(t, err)
	late, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = late.Close() })

	sup.Cancel()
	require.ErrorIs(t, sup.Install(late), context.Canceled)
	assert.EqualValues(t, 1, setups.Load(), "no setup ran on the late connection")
	assert.False(t, late.IsClosed())
	require.NoError(t, sup.Close())
}

// Repeated Close-during-redial cycles must not leak goroutines: the helper that dial leaves
// behind for the abandoned redial ends once redial returns. The injected redial is bounded (the
// test releases it after Close), as a production redial must be: amqp.Dial ends at its dial
// timeout, and an unbounded redial would hold the helper, and its connection, forever.
//
// This test must stay non-parallel, and so must the rest of the package: it compares
// process-wide runtime.NumGoroutine counts, so a t.Parallel test running alongside would add
// and remove goroutines and perturb the baseline. TestPackageHasNoParallelTests enforces that.
func TestSupervise_AbandonedRedialsDoNotLeakGoroutines(t *testing.T) {
	const cycles = 20
	cycle := func() {
		conn, err := amqp.Dial(amqpURL)
		require.NoError(t, err)
		entered := make(chan struct{})
		release := make(chan struct{})
		sup, err := rabbitmq.Supervise(conn,
			func() (*amqp.Connection, error) {
				close(entered)
				<-release
				return nil, errors.New("abandoned")
			},
			func(context.Context, *amqp.Connection, func(error)) (func(), error) { return nil, nil },
			rabbitmq.WithSuperviseRetryDelay(time.Millisecond))
		require.NoError(t, err)
		require.NoError(t, conn.Close()) // lost: the watcher redials and blocks inside redial
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("redial was not attempted")
		}
		require.NoError(t, sup.Close()) // abandons the redial in flight
		close(release)                  // bounded: the redial ends, the helper must follow
	}

	cycle() // warm-up: one-time runtime and client goroutines stay out of the baseline
	waitSettled := func(limit int) int {
		var n int
		require.Eventually(t, func() bool { n = runtime.NumGoroutine(); return n <= limit },
			10*time.Second, 20*time.Millisecond)
		return n
	}
	time.Sleep(100 * time.Millisecond)
	baseline := runtime.NumGoroutine()
	for i := 0; i < cycles; i++ {
		cycle()
	}
	// A leak is one goroutine per cycle; the slack covers unrelated runtime goroutines only.
	waitSettled(baseline + 3)
}
