package main

import (
	"context"
	"errors"
	amqp "github.com/rabbitmq/amqp091-go"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"gorm.io/gorm"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/customer-management/internal/privacy"

	kit "tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/pkg/rabbitmq/topologytest"
)

func envOf(overrides map[string]string, drop ...string) func(string, string) string {
	m := map[string]string{}
	for k, v := range erasureEnvDefaults {
		m[k] = v
	}
	for k, v := range overrides {
		m[k] = v
	}
	for _, k := range drop {
		delete(m, k)
	}
	return func(k, f string) string {
		if v, ok := m[k]; ok {
			return v
		}
		return f
	}
}

func TestLoadErasureSettingsReadsTheKitsEnvironment(t *testing.T) {
	cfg, err := loadErasureSettings(envOf(map[string]string{"ERASURE_EXPECTED_SERVICES": " account-payment, quote ,,quote", "ERASURE_RETRY_INTERVAL": "5s"}))
	require.NoError(t, err)
	assert.Equal(t, []string{"account-payment", "quote"}, cfg.expected)
	assert.Equal(t, 5*time.Second, cfg.retryInterval)
	assert.NotNil(t, cfg.keys)
	assert.NotNil(t, cfg.journal)

	cfg, err = loadErasureSettings(envOf(nil))
	require.NoError(t, err)
	assert.Equal(t, 30*time.Second, cfg.retryInterval, "the default retry interval")
}

func TestLoadErasureSettingsFailsClosed(t *testing.T) {
	// No keys outside an allowlisted APP_ENV: the service does not start on the public dev keys.
	_, err := loadErasureSettings(envOf(map[string]string{"APP_ENV": "production"}))
	assert.ErrorIs(t, err, kit.ErrKeysMissing)
	_, err = loadErasureSettings(envOf(nil, "APP_ENV"))
	assert.ErrorIs(t, err, kit.ErrKeysMissing, "an unset APP_ENV is not a development environment")

	_, err = loadErasureSettings(envOf(map[string]string{"ERASURE_EXPECTED_SERVICES": " , "}))
	assert.ErrorContains(t, err, "ERASURE_EXPECTED_SERVICES is required")
	_, err = loadErasureSettings(envOf(nil, "ERASURE_EXPECTED_SERVICES"))
	assert.ErrorContains(t, err, "ERASURE_EXPECTED_SERVICES is required")

	for _, name := range []string{"ERASURE_JOURNAL_ENDPOINT", "ERASURE_JOURNAL_BUCKET", "ERASURE_JOURNAL_ACCESS_KEY", "ERASURE_JOURNAL_SECRET_KEY"} {
		_, err = loadErasureSettings(envOf(nil, name))
		assert.ErrorContains(t, err, name+" is required", "the journal credential is mandatory: no delete without the journal")
	}
	_, err = loadErasureSettings(envOf(map[string]string{"ERASURE_JOURNAL_ENDPOINT": "http://bad endpoint"}))
	assert.Error(t, err)

	for _, bad := range []string{"soon", "0", "-5s"} {
		_, err = loadErasureSettings(envOf(map[string]string{"ERASURE_RETRY_INTERVAL": bad}))
		assert.ErrorContains(t, err, "ERASURE_RETRY_INTERVAL", bad)
	}
}

func TestLedgerRetentionIsOptionalAndNeverUnderTheNinetyDayFloor(t *testing.T) {
	cfg, err := loadErasureSettings(envOf(nil))
	require.NoError(t, err)
	assert.Zero(t, cfg.ledgerRetention, "unset: the ledger is kept and the deployer is warned")

	cfg, err = loadErasureSettings(envOf(map[string]string{"ERASURE_LEDGER_RETENTION": "2880h"}))
	require.NoError(t, err)
	assert.Equal(t, 2880*time.Hour, cfg.ledgerRetention)
	cfg, err = loadErasureSettings(envOf(map[string]string{"ERASURE_LEDGER_RETENTION": "2160h"}))
	require.NoError(t, err)
	assert.Equal(t, privacy.MinLedgerRetention, cfg.ledgerRetention, "exactly 90 days is allowed")

	cfg, err = loadErasureSettings(envOf(map[string]string{"ERASURE_LEDGER_RETENTION": "0"}))
	require.NoError(t, err)
	assert.Zero(t, cfg.ledgerRetention, "an explicit 0 means the same as unset: keep for ever, not refused")

	// The floor is a legal guard: one nanosecond under it is refused, exactly on it is accepted.
	_, err = loadErasureSettings(envOf(map[string]string{"ERASURE_LEDGER_RETENTION": (privacy.MinLedgerRetention - time.Nanosecond).String()}))
	assert.ErrorContains(t, err, "under the floor of 2160h0m0s")
	_, err = loadErasureSettings(envOf(map[string]string{"ERASURE_LEDGER_RETENTION": "2159h"}))
	assert.ErrorContains(t, err, "under the floor of 2160h0m0s")
	_, err = loadErasureSettings(envOf(map[string]string{"ERASURE_LEDGER_RETENTION": "soon"}))
	assert.ErrorContains(t, err, "ERASURE_LEDGER_RETENTION")
	_, err = loadErasureSettings(envOf(map[string]string{"ERASURE_LEDGER_RETENTION": "-1h"}))
	assert.ErrorContains(t, err, "ERASURE_LEDGER_RETENTION")
}

func TestSplitServices(t *testing.T) {
	assert.Equal(t, []string{"a", "b"}, splitServices("a, b ,a,,"))
	assert.Empty(t, splitServices(""))
}

// The confirmation consumer is built through the same recorded seam as the others, on the queue the
// kit and scripts/rabbitmq/definitions.json name, bound to evt.privacy.customer.erased.
func TestNewConfirmationConsumer_QueueMatchesDefinitions(t *testing.T) {
	var rec topologytest.Recorder
	orig := newConsumerFunc
	newConsumerFunc = rec.NewConsumerWithConnection
	defer func() { newConsumerFunc = orig }()

	c, err := newConfirmationConsumer(nil, func(context.Context, []byte) error { return nil })
	require.NoError(t, err)
	require.NoError(t, c.Close())

	topologytest.AssertConsumes(t, &rec, kit.ConfirmationQueue)
	assert.Equal(t, []string{kit.ConfirmationQueue}, topologytest.Routes(t, kit.ConfirmationExchange, kit.ConfirmationRoutingKey))
}

type failingConsumer struct {
	subscribeErr error
	closed       bool
}

func (f *failingConsumer) Subscribe(string, rabbitmq.ConsumerHandler) error { return f.subscribeErr }
func (f *failingConsumer) Close() error                                     { f.closed = true; return nil }

func TestNewConfirmationConsumer_Failures(t *testing.T) {
	orig := newConsumerFunc
	defer func() { newConsumerFunc = orig }()
	handler := func(context.Context, []byte) error { return nil }

	newConsumerFunc = rabbitmqConsumerFunc(nil, errors.New("no channel"))
	_, err := newConfirmationConsumer(nil, handler)
	assert.ErrorContains(t, err, "no channel")

	fc := &failingConsumer{subscribeErr: errors.New("bind failed")}
	newConsumerFunc = rabbitmqConsumerFunc(fc, nil)
	_, err = newConfirmationConsumer(nil, handler)
	assert.ErrorContains(t, err, "bind failed")
	assert.True(t, fc.closed, "a consumer that cannot subscribe is released")
}

func rabbitmqConsumerFunc(c rabbitmq.Consumer, err error) func(*amqp.Connection, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
	return func(*amqp.Connection, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
		return c, err
	}
}

func runWithMocks(ctx context.Context) error {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	env := func(k, f string) string {
		if k == "HTTP_PORT" {
			return testHTTPPort
		}
		if k == "CUSTOMER_MANAGEMENT_OUTBOX_RETENTION" || k == "APP_ENV" || strings.HasPrefix(k, "ERASURE_") {
			return erasureTestEnv(func(string, string) string { return "" })(k, f)
		}
		return "0"
	}
	return run(ctx, env,
		func(string) (*gorm.DB, error) { return sharedDB, nil },
		func(string) (*amqp.Connection, error) { return amqp.Dial(rabbitURL) },
		func(string) error { return nil },
		func(string) (rabbitmq.Publisher, error) { return &mockPublisher{}, nil },
		func(*amqp.Connection) (commandListener, error) { return nil, nil },
		func(*amqp.Connection) (rabbitmq.Consumer, error) { return &mockConsumer{}, nil },
		logger)
}

func TestRun_ConfirmationConsumerFailureIsReturned(t *testing.T) {
	withoutPruner(t)
	orig := newConfirmationConsumer
	newConfirmationConsumer = func(*amqp.Connection, rabbitmq.ConsumerHandler) (rabbitmq.Consumer, error) {
		return nil, errors.New("confirmations unavailable")
	}
	defer func() { newConfirmationConsumer = orig }()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err := runWithMocks(ctx)
	require.Error(t, err)
	assert.ErrorContains(t, err, "erasure confirmation consumer")
}

// The gauges are registered once per process; another collector with the same names must not stop
// the service from starting.
func TestRun_GaugesAlreadyRegisteredIsOnlyWarned(t *testing.T) {
	withoutPruner(t)
	other := privacy.NewCollector(nil, privacy.DefaultReportAfter)
	require.NoError(t, prometheus.Register(other))
	defer prometheus.Unregister(other)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	assert.NoError(t, runWithMocks(ctx))
}
