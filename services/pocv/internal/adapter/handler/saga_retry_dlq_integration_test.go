package handler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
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

// probe is what a failed attempt leaves behind: inTx is what the attempt itself saw inside its
// transaction right before it failed (its writes), after is what any other connection sees once
// the transaction has ended (what survived).
type probe struct {
	inTx, after snapshot
}

// failingCommitTM wraps the real transaction manager: for the first `failures` runs it lets fn
// do all of its writes (the saga update and the outbox insert), then fails before the commit, so
// the transaction rolls back. It records a probe of every such attempt.
type failingCommitTM struct {
	ports.TransactionManager
	env      *sagaEnv
	failures int64
	calls    atomic.Int64
	mu       sync.Mutex
	probes   []probe
}

func (m *failingCommitTM) Run(ctx context.Context, fn func(context.Context) error) error {
	var in snapshot
	err := m.TransactionManager.Run(ctx, func(c context.Context) error {
		if err := fn(c); err != nil {
			return err
		}
		if m.calls.Add(1) > m.failures {
			return nil
		}
		tx, ok := repository.DBFromContext(c)
		if !ok {
			return errors.New("no transaction in context")
		}
		in = m.env.snapshotOn(tx)
		return errTransient
	})
	if errors.Is(err, errTransient) {
		after := m.env.snapshotOn(m.env.db)
		m.mu.Lock()
		m.probes = append(m.probes, probe{inTx: in, after: after})
		m.mu.Unlock()
	}
	return err
}

func (m *failingCommitTM) recorded() []probe {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]probe(nil), m.probes...)
}

type sagaEnv struct {
	mgmtURL  string
	vhost    string
	tm       *failingCommitTM
	db       *gorm.DB
	sqlDB    *sql.DB
	repo     *flakyRepo
	ch       *amqp.Channel
	attempts atomic.Int64 // handler invocations
}

// The package shares one Postgres and one RabbitMQ container, started lazily by the first
// integration test and terminated by TestMain. Isolation: every test gets its own Postgres
// database and its own RabbitMQ virtual host, so the queue names stay the production ones
// (q.pocv.saga, checked against definitions.json) while the management API's per-queue counters
// (ack, redeliver) are per test.
var (
	sharedOnce sync.Once
	sharedErr  error
	sharedPG   *tcpostgres.PostgresContainer
	sharedMQ   *tcrabbit.RabbitMQContainer
	sharedPGDB *sql.DB // admin connection to the shared server
	sharedPGU  string  // its connection string
	sharedAMQP string
	sharedMgmt string
)

func TestMain(m *testing.M) {
	code := m.Run()
	ctx := context.Background()
	if sharedPGDB != nil {
		_ = sharedPGDB.Close()
	}
	if sharedPG != nil {
		_ = sharedPG.Terminate(ctx)
	}
	if sharedMQ != nil {
		_ = sharedMQ.Terminate(ctx)
	}
	os.Exit(code)
}

func startShared() error {
	ctx := context.Background()
	var err error
	sharedPG, err = tcpostgres.Run(ctx, "postgres:15",
		tcpostgres.WithDatabase("testdb"), tcpostgres.WithUsername("postgres"), tcpostgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
			WithOccurrence(2).WithStartupTimeout(60*time.Second)))
	if err != nil {
		return err
	}
	if sharedPGU, err = sharedPG.ConnectionString(ctx, "sslmode=disable"); err != nil {
		return err
	}
	if sharedPGDB, err = sql.Open("pgx", sharedPGU); err != nil {
		return err
	}
	sharedMQ, err = tcrabbit.Run(ctx, "rabbitmq:3-management",
		testcontainers.WithWaitStrategy(wait.ForLog("Server startup complete").WithStartupTimeout(60*time.Second)))
	if err != nil {
		return err
	}
	if sharedAMQP, err = sharedMQ.AmqpURL(ctx); err != nil {
		return err
	}
	sharedMgmt, err = sharedMQ.PortEndpoint(ctx, "15672/tcp", "http")
	return err
}

func requireShared(t *testing.T) {
	t.Helper()
	sharedOnce.Do(func() { sharedErr = startShared() })
	require.NoError(t, sharedErr)
}

// startPostgres creates a migrated database of its own on the shared server.
func startPostgres(t *testing.T) string {
	t.Helper()
	requireShared(t)
	name := "t_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err := sharedPGDB.Exec("CREATE DATABASE " + name)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = sharedPGDB.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)") })
	u, err := url.Parse(sharedPGU)
	require.NoError(t, err)
	u.Path = "/" + name
	require.NoError(t, pgmigrations.Migrate(u.String()))
	return u.String()
}

func mgmtDo(t *testing.T, base, method, path, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, base+path, strings.NewReader(body))
	require.NoError(t, err)
	req.SetBasicAuth("guest", "guest")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return resp
}

// startRabbit creates a virtual host of its own on the shared broker and returns the AMQP URL
// into it plus the management URL and the vhost name.
func startRabbit(t *testing.T) (amqpURL, mgmtURL, vhost string) {
	t.Helper()
	requireShared(t)
	vhost = "t-" + uuid.NewString()
	ev := url.PathEscape(vhost)
	resp := mgmtDo(t, sharedMgmt, http.MethodPut, "/api/vhosts/"+ev, "")
	_ = resp.Body.Close()
	require.Less(t, resp.StatusCode, 300)
	resp = mgmtDo(t, sharedMgmt, http.MethodPut, "/api/permissions/"+ev+"/guest",
		`{"configure":".*","write":".*","read":".*"}`)
	_ = resp.Body.Close()
	require.Less(t, resp.StatusCode, 300)
	t.Cleanup(func() {
		if r := mgmtDoQuiet(sharedMgmt, http.MethodDelete, "/api/vhosts/"+ev); r != nil {
			_ = r.Body.Close()
		}
	})
	return sharedAMQP + "/" + ev, sharedMgmt, vhost
}

func mgmtDoQuiet(base, method, path string) *http.Response {
	req, err := http.NewRequest(method, base+path, nil)
	if err != nil {
		return nil
	}
	req.SetBasicAuth("guest", "guest")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	return resp
}

// startSagaEnv starts Postgres and RabbitMQ and subscribes the real handler on q.pocv.saga with
// the production consumer, except for a short retry backoff.
// commitFailures is the number of leading transactions that fail after all their writes.
func startSagaEnv(t *testing.T, failures int64, commitFailures int64, maxRetries int) *sagaEnv {
	t.Helper()
	pgURL := startPostgres(t)
	amqpURL, mgmtURL, vhost := startRabbit(t)

	db, err := gorm.Open(gormPostgres.Open(pgURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	env := &sagaEnv{db: db, sqlDB: sqlDB, mgmtURL: mgmtURL, vhost: vhost}
	env.repo = &flakyRepo{SagaRepository: repository.NewSagaRepository(db), failures: failures}
	env.tm = &failingCommitTM{TransactionManager: repository.NewTransactionManager(db), env: env, failures: commitFailures}
	uc := usecase.NewSagaUseCase(env.repo, env.tm, nil)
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
func (e *sagaEnv) seedSaga(t *testing.T, id string) (cartID string) {
	t.Helper()
	now := time.Now().UTC()
	cartID = uuid.NewString()
	saga := &domain.SagaInstance{
		ID: id, CartID: cartID, Status: domain.SagaStatusInProgress, CurrentStep: domain.StepInventory,
		Payload: []byte(`{"totalPriceAmount":10}`), CreatedAt: now, UpdatedAt: now,
	}
	tm := repository.NewTransactionManager(e.db)
	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error {
		return e.repo.Create(ctx, saga, nil)
	}))
	return cartID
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

// outboxRow is an outbox_events row without its generated id and timestamps.
type outboxRow struct {
	Topic, Status, Payload, Headers string
}

type snapshot struct {
	sagas int
	saga  string // the saga row: step, status, payload, history
	// outbox holds every outbox row (topic, payload, headers, status), sorted.
	outbox []outboxRow
}

func (e *sagaEnv) snapshotOn(db *gorm.DB) snapshot {
	var s snapshot
	var sagas []repository.SagaTable
	if err := db.Order("id").Find(&sagas).Error; err != nil {
		panic(err)
	}
	s.sagas = len(sagas)
	for _, r := range sagas {
		s.saga += fmt.Sprintf("%s|%s|%s|%s|%s|%s;", r.ID, r.CurrentStep, r.Status, r.Payload, r.History, r.UpdatedAt.UTC().Format(time.RFC3339Nano))
	}
	var rows []repository.OutboxEventModel
	if err := db.Find(&rows).Error; err != nil {
		panic(err)
	}
	for _, r := range rows {
		s.outbox = append(s.outbox, outboxRow{r.Topic, r.Status, string(r.Payload), string(r.Headers)})
	}
	sort.Slice(s.outbox, func(i, j int) bool {
		return s.outbox[i].Topic+s.outbox[i].Payload < s.outbox[j].Topic+s.outbox[j].Payload
	})
	return s
}

func (e *sagaEnv) snapshot(t *testing.T) snapshot {
	t.Helper()
	return e.snapshotOn(e.db)
}

// queueStats is the management API's view of a queue. Unlike a passive declare, it counts
// unacknowledged messages and the broker's lifetime ack and redelivery counters.
type queueStats struct {
	Ready   int `json:"messages_ready"`
	Unacked int `json:"messages_unacknowledged"`
	Stats   struct {
		Ack       int `json:"ack"`
		Redeliver int `json:"redeliver"`
	} `json:"message_stats"`
}

func (e *sagaEnv) queueStats(t *testing.T, queue string) queueStats {
	t.Helper()
	resp := mgmtDo(t, e.mgmtURL, http.MethodGet, "/api/queues/"+url.PathEscape(e.vhost)+"/"+queue, "")
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var qs queueStats
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&qs))
	return qs
}

const sagaID = "11111111-2222-4333-8444-555555555555"

// expectedPaymentStepOutbox is exactly what a successful inventory-reserved step queues: the
// payment authorization command and the saga status event, for this saga and cart.
func expectedPaymentStepOutbox(cartID string) []outboxRow {
	rows := []outboxRow{
		{Topic: rabbitmq.CmdPaymentTransactionAuthorize, Status: "PENDING", Headers: "",
			Payload: fmt.Sprintf(`{"sagaId":%q,"amount":10,"token":"tok_visa_mock"}`, sagaID)},
		{Topic: rabbitmq.EvtOrderSagaStatusChanged, Status: "PENDING", Headers: "",
			Payload: fmt.Sprintf(`{"sagaId":%q,"cartId":%q,"status":"IN_PROGRESS","currentStep":"PAYMENT"}`, sagaID, cartID)},
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Topic+rows[i].Payload < rows[j].Topic+rows[j].Payload })
	return rows
}

// requireOutbox compares the rows field by field, with payloads as JSON documents.
func requireOutbox(t *testing.T, want, got []outboxRow, msg string) {
	t.Helper()
	require.Len(t, got, len(want), msg)
	for i := range want {
		assert.Equal(t, want[i].Topic, got[i].Topic, msg)
		assert.Equal(t, want[i].Status, got[i].Status, msg)
		assert.JSONEq(t, want[i].Payload, got[i].Payload, msg)
		assert.Equal(t, want[i].Headers, got[i].Headers, msg) // none: the saga has no user or correlation id
	}
}

// requireNoFurtherDelivery proves the acked message is gone and not coming back. The positive
// signal comes first: the broker's own ack counter reaches `acks` (so the figures below were
// sampled after the ack). Then the queue holds nothing, ready or unacknowledged, nothing was
// redelivered, and the handler's attempt counter stays put over a bounded window.
func (e *sagaEnv) requireNoFurtherDelivery(t *testing.T, acks int, attempts int64) {
	t.Helper()
	var qs queueStats
	require.Eventually(t, func() bool {
		qs = e.queueStats(t, sagaQueue)
		return qs.Stats.Ack >= acks
	}, awaitTimeout, 100*time.Millisecond, "the broker never reported the ack")
	assert.Equal(t, acks, qs.Stats.Ack)
	assert.Zero(t, qs.Ready, "no ready message")
	assert.Zero(t, qs.Unacked, "no unacknowledged message")
	assert.Zero(t, qs.Stats.Redeliver, "no redelivery")
	assert.Never(t, func() bool { return e.attempts.Load() != attempts }, 500*time.Millisecond, 20*time.Millisecond,
		"the handler ran again after the ack")
}

func TestSagaRetryDLQ_TransientFailureIsRetriedAndAppliedOnce(t *testing.T) {
	env := startSagaEnv(t, 2, 0, 3)
	cartID := env.seedSaga(t, sagaID)

	env.publish(t, rabbitmq.EvtInventoryResourceReserved, map[string]string{"orderId": sagaID})

	// Two failed deliveries, then the third succeeds and moves the saga to PAYMENT.
	require.Eventually(t, func() bool {
		s, err := env.repo.Get(context.Background(), sagaID)
		return err == nil && s != nil && s.CurrentStep == domain.StepPayment
	}, awaitTimeout, 20*time.Millisecond, "saga never reached the payment step")

	assert.Equal(t, int64(3), env.attempts.Load(), "two transient failures, then one success")
	requireOutbox(t, expectedPaymentStepOutbox(cartID), env.snapshot(t).outbox, "the step's outbox rows")
	assert.Zero(t, env.depth(t, sagaDLQ), "the DLQ stays empty")
	env.requireNoFurtherDelivery(t, 1, 3)
}

// The failure comes after the step's writes: the saga update and the outbox insert are done
// when the transaction fails before its commit. Each failed attempt must leave nothing behind,
// and the delivery that finally succeeds must apply the step once, with exactly the outbox rows
// of a first-try success.
func TestSagaRetryDLQ_FailureAfterWritesRollsBackAndIsAppliedOnce(t *testing.T) {
	const commitFailures = 2
	env := startSagaEnv(t, 0, commitFailures, 3)
	cartID := env.seedSaga(t, sagaID)
	before := env.snapshot(t)
	want := expectedPaymentStepOutbox(cartID)

	env.publish(t, rabbitmq.EvtInventoryResourceReserved, map[string]string{"orderId": sagaID})

	require.Eventually(t, func() bool {
		s, err := env.repo.Get(context.Background(), sagaID)
		return err == nil && s != nil && s.CurrentStep == domain.StepPayment
	}, awaitTimeout, 20*time.Millisecond, "saga never reached the payment step")

	assert.Equal(t, int64(commitFailures+1), env.attempts.Load(), "two rolled-back attempts, then one success")
	probes := env.tm.recorded()
	require.Len(t, probes, commitFailures)
	for i, p := range probes {
		// The attempt really wrote: inside its transaction the step was applied...
		assert.Contains(t, p.inTx.saga, string(domain.StepPayment), "attempt %d wrote the saga step", i+1)
		requireOutbox(t, want, p.inTx.outbox, fmt.Sprintf("attempt %d outbox rows inside its transaction", i+1))
		// ... and the rollback left nothing of it.
		assert.Equal(t, before, p.after, "attempt %d left a partial write behind", i+1)
	}

	final := env.snapshot(t)
	assert.Contains(t, final.saga, string(domain.StepPayment))
	requireOutbox(t, want, final.outbox, "the step is applied exactly once: full outbox rows")
	assert.Zero(t, env.depth(t, sagaDLQ), "the DLQ stays empty")
	env.requireNoFurtherDelivery(t, 1, commitFailures+1)
}

func TestSagaRetryDLQ_PermanentFailureIsDeadLetteredAfterOneAttempt(t *testing.T) {
	env := startSagaEnv(t, 0, 0, 3)
	env.seedSaga(t, sagaID)
	before := env.snapshot(t)

	env.publish(t, rabbitmq.CmdOrderCheckoutSubmit, map[string]string{"cartId": "cart-x", "sagaId": "not-a-uuid"})
	env.awaitDLQ(t)

	assert.Equal(t, int64(1), env.attempts.Load(), "a permanent error is not retried")
	assert.Zero(t, env.repo.calls.Load(), "the repository is never reached")
	assert.Equal(t, before, env.snapshot(t), "saga state and outbox are unchanged")

	// The dead letter is the original message.
	d, ok, err := env.ch.Get(sagaDLQ, true)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rabbitmq.CmdOrderCheckoutSubmit, d.RoutingKey)
	assert.JSONEq(t, `{"cartId":"cart-x","sagaId":"not-a-uuid"}`, string(d.Body))
}

func TestSagaRetryDLQ_ExhaustedRetriesAreDeadLettered(t *testing.T) {
	const maxRetries = 2
	env := startSagaEnv(t, -1, 0, maxRetries)
	env.seedSaga(t, sagaID)
	before := env.snapshot(t)

	env.publish(t, rabbitmq.EvtInventoryResourceReserved, map[string]string{"orderId": sagaID})
	env.awaitDLQ(t)

	assert.Equal(t, int64(1+maxRetries), env.attempts.Load(), "the first attempt plus every retry, no more")
	assert.Equal(t, before, env.snapshot(t), "saga state and outbox are unchanged")
	assert.Contains(t, before.saga, string(domain.StepInventory), "the saga is still at the inventory step")
	assert.Empty(t, before.outbox)

	d, ok, err := env.ch.Get(sagaDLQ, true)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, rabbitmq.EvtInventoryResourceReserved, d.RoutingKey)
}
