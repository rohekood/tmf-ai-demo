package handler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	tcrabbit "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/adapter/handler"
	"tmf/services/pocv/internal/adapter/repository"
	"tmf/services/pocv/internal/core/domain"
	"tmf/services/pocv/internal/core/ports"
	pgmigrations "tmf/services/pocv/internal/infrastructure/postgres"
	"tmf/services/pocv/internal/usecase"
)

// These tests wire the real pocv RabbitMQHandler, use case and Postgres repository through the
// real pkg/rabbitmq Consumer on q.pocv.saga, and check what retry/DLQ (pkg/rabbitmq/README.md)
// does to a saga step: a transient failure is retried and applied once, a permanent one is
// dead-lettered after one attempt, an exhausted one is dead-lettered after the last retry.

const (
	sagaExchange = "ex.domain.order"
	sagaQueue    = "q.pocv.saga"
	sagaDLQ      = sagaQueue + rabbitmq.DeadLetterQueueSuffix
	retryBackoff = 20 * time.Millisecond
	awaitTimeout = 30 * time.Second
)

var errTransient = errors.New("injected transient database failure")

// flakyRepo is the real repository whose GetForUpdate (the first read of every reply step)
// fails with a transient error for the first `failures` calls (a negative value: always).
type flakyRepo struct {
	ports.SagaRepository
	failures int64
	calls    atomic.Int64
}

func (r *flakyRepo) GetForUpdate(ctx context.Context, id string) (*domain.SagaInstance, error) {
	if n := r.calls.Add(1); r.failures < 0 || n <= r.failures {
		return nil, errTransient
	}
	return r.SagaRepository.GetForUpdate(ctx, id)
}

type sagaEnv struct {
	db       *gorm.DB
	sqlDB    *sql.DB
	repo     *flakyRepo
	ch       *amqp.Channel
	attempts atomic.Int64 // handler invocations
}

func startPostgres(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	c, err := tcpostgres.Run(ctx, "postgres:15",
		tcpostgres.WithDatabase("testdb"), tcpostgres.WithUsername("postgres"), tcpostgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(60*time.Second)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Terminate(ctx) })
	url, err := c.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	require.NoError(t, pgmigrations.Migrate(url))
	return url
}

func startRabbit(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	c, err := tcrabbit.Run(ctx, "rabbitmq:3-management",
		testcontainers.WithWaitStrategy(wait.ForLog("Server startup complete").WithStartupTimeout(60*time.Second)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Terminate(ctx) })
	url, err := c.AmqpURL(ctx)
	require.NoError(t, err)
	return url
}

// startSagaEnv starts Postgres and RabbitMQ and subscribes the real handler on q.pocv.saga with
// the production consumer, except for a short retry backoff.
func startSagaEnv(t *testing.T, failures int64, maxRetries int) *sagaEnv {
	t.Helper()
	pgURL := startPostgres(t)
	amqpURL := startRabbit(t)

	db, err := gorm.Open(gormPostgres.Open(pgURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	env := &sagaEnv{db: db, sqlDB: sqlDB}
	env.repo = &flakyRepo{SagaRepository: repository.NewSagaRepository(db), failures: failures}
	uc := usecase.NewSagaUseCase(env.repo, repository.NewTransactionManager(db), nil)
	h := handler.NewRabbitMQHandler(uc, nil)

	consumer, err := rabbitmq.NewConsumer(amqpURL, sagaExchange, sagaQueue,
		rabbitmq.WithMessageTimeout(30*time.Second),
		rabbitmq.WithMaxRetries(maxRetries), rabbitmq.WithRetryBackoff(retryBackoff))
	require.NoError(t, err)
	t.Cleanup(func() { _ = consumer.Close() })
	require.NoError(t, consumer.Subscribe("#", func(ctx context.Context, payload []byte) error {
		env.attempts.Add(1)
		return h.HandleSagaEvent(ctx, payload)
	}))

	conn, err := amqp.Dial(amqpURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	env.ch, err = conn.Channel()
	require.NoError(t, err)
	return env
}

// seedSaga stores a saga waiting for the inventory reply, as StartSaga leaves it.
func (e *sagaEnv) seedSaga(t *testing.T, id string) {
	t.Helper()
	now := time.Now().UTC()
	saga := &domain.SagaInstance{
		ID: id, CartID: uuid.NewString(), Status: domain.SagaStatusInProgress, CurrentStep: domain.StepInventory,
		Payload: []byte(`{"totalPriceAmount":10}`), CreatedAt: now, UpdatedAt: now,
	}
	tm := repository.NewTransactionManager(e.db)
	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error {
		return e.repo.Create(ctx, saga, nil)
	}))
}

func (e *sagaEnv) publish(t *testing.T, key string, body any) {
	t.Helper()
	b, err := json.Marshal(body)
	require.NoError(t, err)
	require.NoError(t, e.ch.PublishWithContext(context.Background(), sagaExchange, key, false, false,
		amqp.Publishing{ContentType: "application/json", DeliveryMode: amqp.Persistent, Body: b}))
}

// depth returns the number of ready messages in the queue.
func (e *sagaEnv) depth(t *testing.T, queue string) int {
	t.Helper()
	info, err := e.ch.QueueDeclarePassive(queue, true, false, false, false, nil)
	require.NoError(t, err)
	return info.Messages
}

func (e *sagaEnv) awaitDLQ(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		return e.depth(t, sagaDLQ) == 1
	}, awaitTimeout, 20*time.Millisecond, "message never reached "+sagaDLQ)
}

func (e *sagaEnv) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, e.sqlDB.QueryRow(query, args...).Scan(&n))
	return n
}

type snapshot struct {
	sagas, outbox int
	saga          *domain.SagaInstance
}

func (e *sagaEnv) snapshot(t *testing.T, id string) snapshot {
	t.Helper()
	s := snapshot{
		sagas:  e.count(t, "SELECT count(*) FROM saga_instances"),
		outbox: e.count(t, "SELECT count(*) FROM outbox_events"),
	}
	if id != "" {
		var err error
		s.saga, err = e.repo.Get(context.Background(), id)
		require.NoError(t, err)
		require.NotNil(t, s.saga)
	}
	return s
}

const sagaID = "11111111-2222-4333-8444-555555555555"

func TestSagaRetryDLQ_TransientFailureIsRetriedAndAppliedOnce(t *testing.T) {
	env := startSagaEnv(t, 2, 3)
	env.seedSaga(t, sagaID)

	env.publish(t, rabbitmq.EvtInventoryResourceReserved, map[string]string{"orderId": sagaID})

	// Two failed deliveries, then the third succeeds and moves the saga to PAYMENT.
	require.Eventually(t, func() bool {
		s, err := env.repo.Get(context.Background(), sagaID)
		return err == nil && s != nil && s.CurrentStep == domain.StepPayment
	}, awaitTimeout, 20*time.Millisecond, "saga never reached the payment step")

	assert.Equal(t, int64(3), env.attempts.Load(), "two transient failures, then one success")
	assert.Equal(t, 1, env.count(t, "SELECT count(*) FROM outbox_events WHERE topic = $1", rabbitmq.CmdPaymentTransactionAuthorize),
		"the step's command is queued exactly once")
	assert.Equal(t, 2, env.count(t, "SELECT count(*) FROM outbox_events"), "payment command and status event only")

	assert.Zero(t, env.depth(t, sagaDLQ), "the DLQ stays empty")
	// A bounded poll rather than a sleep: the queue drains once the success is acked.
	require.Eventually(t, func() bool { return env.depth(t, sagaQueue) == 0 }, awaitTimeout, 20*time.Millisecond)
	assert.Equal(t, int64(3), env.attempts.Load(), "no further delivery after the ack")
}

func TestSagaRetryDLQ_PermanentFailureIsDeadLetteredAfterOneAttempt(t *testing.T) {
	env := startSagaEnv(t, 0, 3)
	env.seedSaga(t, sagaID)
	before := env.snapshot(t, sagaID)

	env.publish(t, rabbitmq.CmdOrderCheckoutSubmit, map[string]string{"cartId": "cart-x", "sagaId": "not-a-uuid"})
	env.awaitDLQ(t)

	assert.Equal(t, int64(1), env.attempts.Load(), "a permanent error is not retried")
	assert.Zero(t, env.repo.calls.Load(), "the repository is never reached")
	assert.Equal(t, before, env.snapshot(t, sagaID), "saga state and outbox are unchanged")

	// The dead letter is the original message.
	d, ok, err := env.ch.Get(sagaDLQ, true)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rabbitmq.CmdOrderCheckoutSubmit, d.RoutingKey)
	assert.JSONEq(t, `{"cartId":"cart-x","sagaId":"not-a-uuid"}`, string(d.Body))
}

func TestSagaRetryDLQ_ExhaustedRetriesAreDeadLettered(t *testing.T) {
	const maxRetries = 2
	env := startSagaEnv(t, -1, maxRetries)
	env.seedSaga(t, sagaID)
	before := env.snapshot(t, sagaID)

	env.publish(t, rabbitmq.EvtInventoryResourceReserved, map[string]string{"orderId": sagaID})
	env.awaitDLQ(t)

	assert.Equal(t, int64(1+maxRetries), env.attempts.Load(), "the first attempt plus every retry, no more")
	assert.Equal(t, before, env.snapshot(t, sagaID), "saga state and outbox are unchanged")
	assert.Equal(t, domain.StepInventory, before.saga.CurrentStep)

	d, ok, err := env.ch.Get(sagaDLQ, true)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rabbitmq.EvtInventoryResourceReserved, d.RoutingKey)
}
