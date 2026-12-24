package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"tmf/pkg/porttest"
	prabbit "tmf/pkg/rabbitmq"
	"tmf/services/credit-check/internal/adapter/health"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/rabbitmq"
)

var testRabbitURL string

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests starts the broker and runs the tests; the container is terminated by a defer.
func runTests(m *testing.M) int {
	ctx := context.Background()
	rmqContainer, err := rabbitmq.Run(ctx,
		"rabbitmq:3.12-management-alpine",
		testcontainers.WithEnv(map[string]string{
			"RABBITMQ_DEFAULT_USER": "admin",
			"RABBITMQ_DEFAULT_PASS": "admin",
		}),
	)
	defer func() {
		if rmqContainer != nil {
			_ = rmqContainer.Terminate(ctx)
		}
	}()
	if err != nil {
		log.Printf("Failed to start rabbitmq container: %v", err)
	} else if amqpURL, urlErr := rmqContainer.AmqpURL(ctx); urlErr != nil {
		log.Printf("Failed to get rabbitmq AMQP URL: %v", urlErr)
	} else {
		testRabbitURL = strings.Replace(amqpURL, "guest:guest", "admin:admin", 1)
	}
	if testRabbitURL == "" {
		log.Print("Failed to initialize testcontainers: RabbitMQ URL is empty")
		return 1
	}

	defaultHealthPort = testProbePort
	listenProbes = kernelAssignedPort(listenProbes)
	return m.Run()
}

// testProbePort is the HTTP_PORT value tests use to ask for a kernel-assigned port (porttest).
const testProbePort = porttest.Sentinel

// kernelAssignedPort wraps the probe-server bind so the address ":"+testProbePort binds port 0.
func kernelAssignedPort(listen func(string, http.Handler) (*health.Server, error)) func(string, http.Handler) (*health.Server, error) {
	return func(addr string, h http.Handler) (*health.Server, error) {
		return listen(porttest.Rewrite(addr), h)
	}
}

// boundProbePort makes the next run report the port its probe server bound.
func boundProbePort(t *testing.T) func() string {
	t.Helper()
	bound := porttest.NewBound()
	old := listenProbes
	listenProbes = func(addr string, h http.Handler) (*health.Server, error) {
		srv, err := old(addr, h)
		if err == nil {
			bound.Record(srv.Addr())
		}
		return srv, err
	}
	t.Cleanup(func() { listenProbes = old })
	return func() string { t.Helper(); return bound.Wait(t, "probe server") }
}

func probeStatus(port, path string) int {
	resp, err := http.Get("http://127.0.0.1:" + port + path)
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func waitProbe(t *testing.T, port, path string, want int) {
	t.Helper()
	require.Eventually(t, func() bool { return probeStatus(port, path) == want }, 60*time.Second, 10*time.Millisecond,
		"GET %s never answered %d", path, want)
}

func testEnv(extra map[string]string) func(string) string {
	return func(k string) string {
		if v, ok := extra[k]; ok {
			return v
		}
		switch k {
		case "RABBITMQ_URL":
			return testRabbitURL
		case "HTTP_PORT":
			return testProbePort
		}
		return ""
	}
}

func TestRun_RejectsAnInvalidHealthPortBeforeConnecting(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		switch k {
		case "RABBITMQ_URL":
			return "amqp://unreachable.invalid/"
		case "HTTP_PORT":
			return "0"
		}
		return ""
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid HTTP_PORT")
}

func TestRun_RejectsInvalidCurrencyLimitsBeforeConnecting(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		switch k {
		case "RABBITMQ_URL":
			return "amqp://unreachable.invalid/"
		case "CREDIT_CURRENCY_LIMITS":
			return `{"GBP":{"arrearsLargeFrom":0}}`
		}
		return ""
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid CREDIT_CURRENCY_LIMITS")
}

func TestRun_FailsWhenTheHealthPortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	err = run(context.Background(), testEnv(map[string]string{"HTTP_PORT": port}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to start health server")
}

func TestRun_RabbitDialFails(t *testing.T) {
	orig := dialRabbit
	dialRabbit = func(string) (*amqp.Connection, error) { return nil, errors.New("broker down") }
	defer func() { dialRabbit = orig }()

	err := run(context.Background(), testEnv(nil))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
}

func TestRun_BadRabbitURL(t *testing.T) {
	err := run(context.Background(), testEnv(map[string]string{"RABBITMQ_URL": "amqp://invalid:invalid@localhost:1/"}))
	require.Error(t, err)
}

func TestRun_PublisherFails(t *testing.T) {
	orig := newPublisher
	newPublisher = func(string) (prabbit.Publisher, error) { return nil, errors.New("no publisher") }
	defer func() { newPublisher = orig }()

	err := run(context.Background(), testEnv(nil))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create publisher")
}

type fakeConsumer struct{ err error }

func (f fakeConsumer) Subscribe(string, prabbit.ConsumerHandler) error { return f.err }
func (fakeConsumer) Close() error                                      { return nil }

func TestRun_ConsumerFailures(t *testing.T) {
	t.Run("create", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return nil, errors.New("channel refused")
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv(nil))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.credit.rpc")
	})
	t.Run("subscribe", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{err: errors.New("bind refused")}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), testEnv(nil))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.credit.rpc: failed to bind cmd.credit.check.assess")
	})
}

func TestRun_ServesProbes(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv(nil)) }()
	port := probePort()

	waitProbe(t, port, "/healthz", http.StatusOK)
	waitProbe(t, port, "/readyz", http.StatusOK)
	cancel()
	require.NoError(t, <-done)
}

// askCreditCheck sends the command through the real broker the way the checkout will and
// returns the decoded answer.
func askCreditCheck(t *testing.T, client *prabbit.RPCClient, payload any) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	raw, err := client.RequestToExchange(ctx, "ex.domain.sales", "cmd.credit.check.assess", payload)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

// TestRun_AnswersACreditCheckEndToEnd drives the real wiring: the command goes through the
// broker to the service and the three outcomes, the exemption list from the environment and the
// error envelope come back through the caller's reply queue.
func TestRun_AnswersACreditCheckEndToEnd(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, testEnv(map[string]string{"CREDIT_EXEMPT_CUSTOMER_IDS": "vip-1, vip-2",
			"CREDIT_CURRENCY_LIMITS": `{"GBP":{"arrearsLargeFrom":85,"arrearsHardLimit":430,"highCommitmentFrom":215}}`}))
	}()
	waitProbe(t, probePort(), "/readyz", http.StatusOK)

	client, err := prabbit.NewRPCClient(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	approved := askCreditCheck(t, client, map[string]any{"customerId": "c-1", "monthlyAmount": 49.9, "tenureMonths": 30})
	assert.Equal(t, "approved", approved["decision"])
	assert.EqualValues(t, 610, approved["score"])

	referred := askCreditCheck(t, client, map[string]any{"customerId": "c-2", "arrearsAmount": 100})
	assert.Equal(t, "referred", referred["decision"])

	declined := askCreditCheck(t, client, map[string]any{"customerId": "c-3", "defaultsLast24Months": 2})
	assert.Equal(t, "declined", declined["decision"])
	assert.Equal(t, []any{"PRIOR_DEFAULTS"}, declined["reasons"])

	exempt := askCreditCheck(t, client, map[string]any{"customerId": "vip-2", "defaultsLast24Months": 9})
	assert.Equal(t, "approved", exempt["decision"])
	assert.Equal(t, []any{"EXEMPT_CUSTOMER"}, exempt["reasons"])

	// GBP has configured limits: 215 is its high-commitment boundary, 216 is over it.
	gbpAtLimit := askCreditCheck(t, client, map[string]any{"customerId": "c-4", "currency": "GBP", "monthlyAmount": 215})
	assert.Equal(t, "approved", gbpAtLimit["decision"])
	gbpOver := askCreditCheck(t, client, map[string]any{"customerId": "c-4", "currency": "GBP", "monthlyAmount": 216})
	assert.Equal(t, "referred", gbpOver["decision"])
	unconfigured := askCreditCheck(t, client, map[string]any{"customerId": "c-5", "currency": "USD", "monthlyAmount": 10})
	assert.Equal(t, "unsupported_currency", unconfigured["code"])
	assert.NotContains(t, unconfigured, "decision")

	bad := askCreditCheck(t, client, map[string]any{"monthlyAmount": 1})
	assert.Equal(t, "invalid_request", bad["code"])

	cancel()
	require.NoError(t, <-done)
}

func TestMainExecution(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel()
	}()
	require.NoError(t, run(ctx, testEnv(nil)))
}

func TestRun_DefaultsTheBrokerURL(t *testing.T) {
	var got string
	orig := newPublisher
	newPublisher = func(url string) (prabbit.Publisher, error) { got = url; return nil, errors.New("stop here") }
	defer func() { newPublisher = orig }()

	require.Error(t, run(context.Background(), func(k string) string {
		if k == "HTTP_PORT" {
			return testProbePort
		}
		return ""
	}))
	assert.Equal(t, "amqp://guest:guest@localhost:5672/", got)
}

// The production failure: the broker drops the service's connections while it runs. The service
// must keep working afterwards, not just stay up: the consumer is rebuilt on the reconnected
// connection and the command is answered again. Runs against a broker this test owns:
// close_all_connections drops every client connection on it.
func TestRun_AnswersAgainAfterBrokerConnectionLoss(t *testing.T) {
	ctx := context.Background()
	rmq, err := rabbitmq.Run(ctx, "rabbitmq:3.12-management-alpine")
	require.NoError(t, err)
	t.Cleanup(func() { _ = rmq.Terminate(ctx) })
	url, err := rmq.AmqpURL(ctx)
	require.NoError(t, err)

	oldDelay := rabbitRetryDelay
	// Long enough that the readiness check can observe the reconnect window.
	rabbitRetryDelay = 750 * time.Millisecond
	t.Cleanup(func() { rabbitRetryDelay = oldDelay })
	probePort := boundProbePort(t)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(runCtx, testEnv(map[string]string{"RABBITMQ_URL": url}))
	}()
	port := probePort()
	waitProbe(t, port, "/readyz", http.StatusOK)

	code, _, err := rmq.Exec(ctx, []string{"rabbitmqctl", "close_all_connections", "test"})
	require.NoError(t, err)
	require.Equal(t, 0, code)

	// While the supervisor rebuilds the connection the service is not ready but stays alive: a
	// broker outage must not make the orchestrator kill the pod.
	waitProbe(t, port, "/readyz", http.StatusServiceUnavailable)
	assert.Equal(t, http.StatusOK, probeStatus(port, "/healthz"))
	waitProbe(t, port, "/readyz", http.StatusOK)

	require.Eventually(t, func() bool {
		client, err := prabbit.NewRPCClient(url)
		if err != nil {
			return false
		}
		defer func() { _ = client.Close() }()
		reqCtx, cancelReq := context.WithTimeout(ctx, 3*time.Second)
		defer cancelReq()
		raw, err := client.RequestToExchange(reqCtx, "ex.domain.sales", "cmd.credit.check.assess", map[string]any{"customerId": "c-1"})
		return err == nil && strings.Contains(string(raw), `"approved"`)
	}, 60*time.Second, 200*time.Millisecond, "the command is not answered after the reconnect")

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run did not stop after the context was cancelled")
	}
}

func TestMain_Signal(t *testing.T) {
	_ = os.Setenv("RABBITMQ_URL", testRabbitURL)
	t.Cleanup(func() { _ = os.Unsetenv("RABBITMQ_URL") })

	go func() {
		time.Sleep(500 * time.Millisecond)
		p, err := os.FindProcess(os.Getpid())
		if err == nil {
			_ = p.Signal(os.Interrupt)
		}
	}()

	main()
}

func TestMain_FatalErrorExitsWithOne(t *testing.T) {
	_ = os.Setenv("HTTP_PORT", "not-a-port")
	t.Cleanup(func() { _ = os.Unsetenv("HTTP_PORT") })
	code := -1
	orig := exit
	exit = func(c int) { code = c }
	defer func() { exit = orig }()

	main()

	assert.Equal(t, 1, code)
}
