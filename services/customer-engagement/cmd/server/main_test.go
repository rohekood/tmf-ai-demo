package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tmf/pkg/apiauth/apiauthtest"
	"tmf/pkg/health"
	"tmf/pkg/porttest"
	prabbit "tmf/pkg/rabbitmq"
	"tmf/services/customer-engagement/internal/adapter/channel"
	"tmf/services/customer-engagement/internal/core/domain"
	"tmf/services/customer-engagement/internal/core/ports"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var (
	testDBURL     string
	testRabbitURL string
	// testIssuer is the token issuer the service under test trusts, started by runTests.
	testIssuer *apiauthtest.Issuer
)

// token mints a token of the test issuer.
func token(sub string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: sub, Scopes: scopes})
}

// operatorToken holds every scope the API checks: the token apiGet sends.
func operatorToken() string {
	return token("test-operator", "communication:read:any", "loyalty:read:any")
}

// apiGet is GET url as the operator.
func apiGet(url string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+operatorToken())
	return http.DefaultClient.Do(req)
}

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests starts the containers and runs the tests. The containers are terminated by defers,
// so one that already started is cleaned up even when the other fails to start.
func runTests(m *testing.M) int {
	ctx := context.Background()

	pgContainer, err := postgres.Run(ctx,
		"postgres:15",
		postgres.WithDatabase("engagement_db"),
		postgres.WithUsername("testuser"),
		postgres.WithPassword("testpass"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(30*time.Second)),
	)
	// Terminate even when Run returns an error: it may still hand back the started container.
	defer func() {
		if pgContainer != nil {
			_ = pgContainer.Terminate(ctx)
		}
	}()
	if err != nil {
		log.Printf("Failed to start postgres container: %v", err)
	} else if connStr, connErr := pgContainer.ConnectionString(ctx, "sslmode=disable"); connErr != nil {
		log.Printf("Failed to get postgres connection string: %v", connErr)
	} else {
		testDBURL = connStr
	}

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
		if readyErr := awaitBroker(testRabbitURL, brokerReadyTimeout); readyErr != nil {
			log.Printf("RabbitMQ container started but the broker is not ready: %v", readyErr)
			testRabbitURL = ""
		}
	}
	if testDBURL == "" || testRabbitURL == "" {
		log.Print("Failed to initialize testcontainers: DB or RabbitMQ URL is empty")
		return 1
	}

	stop, err := startCustomerManagement(testRabbitURL)
	if err != nil {
		log.Printf("Failed to start the Customer Management responder: %v", err)
		return 1
	}
	defer stop()

	var stopIssuer func()
	testIssuer, stopIssuer = apiauthtest.Start()
	defer stopIssuer()

	defaultPort = testProbePort
	listen = kernelAssignedPort(listen)
	return m.Run()
}

// fixedCustomers holds the party type a test gave a customer after the fact (customer id to party
// type): an operator fixing the customer in Customer Management, before replaying its order.
var fixedCustomers sync.Map

// startCustomerManagement answers query.customer.get on customer.events the way Customer
// Management's pricing-summary RPC handler does, from the prefix of the customer id: "cust-" is an
// Individual, "org-" an Organization, "robot-" has another party type, "blank-" none, and any other
// customer is unknown (a NOT_FOUND error reply).
func startCustomerManagement(url string) (func(), error) {
	conn, err := amqp.Dial(url)
	if err != nil {
		return nil, err
	}
	ch, err := conn.Channel()
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := ch.ExchangeDeclare("customer.events", "topic", true, false, false, false, nil); err != nil {
		_ = conn.Close()
		return nil, err
	}
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := ch.QueueBind(q.Name, "query.customer.get", "customer.events", false, nil); err != nil {
		_ = conn.Close()
		return nil, err
	}
	deliveries, err := ch.Consume(q.Name, "", true, false, false, false, nil)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	go func() {
		for d := range deliveries {
			var req struct {
				CustomerID string `json:"customerId"`
			}
			_ = json.Unmarshal(d.Body, &req)
			reply := map[string]any{"id": req.CustomerID, "tier": "Standard", "segment": "Residential", "status": "Active"}
			override, fixed := fixedCustomers.Load(req.CustomerID)
			switch {
			case fixed:
				reply["partyType"] = override
			case strings.HasPrefix(req.CustomerID, "cust-"):
				reply["partyType"] = "Individual"
			case strings.HasPrefix(req.CustomerID, "org-"):
				reply["partyType"] = "Organization"
			case strings.HasPrefix(req.CustomerID, "robot-"):
				reply["partyType"] = "Robot"
			case strings.HasPrefix(req.CustomerID, "blank-"):
				reply["partyType"] = ""
			default:
				reply = map[string]any{"error": "customer not found", "code": "NOT_FOUND"}
			}
			body, _ := json.Marshal(reply)
			_ = ch.PublishWithContext(context.Background(), "", d.ReplyTo, false, false,
				amqp.Publishing{ContentType: "application/json", CorrelationId: d.CorrelationId, Body: body})
		}
	}()
	return func() { _ = conn.Close() }, nil
}

// testProbePort is the HTTP_PORT value tests use to ask for a kernel-assigned port: a valid port,
// because configuration never admits 0, that the bind turns into port 0 (porttest.Rewrite).
const testProbePort = porttest.Sentinel

// kernelAssignedPort wraps the probe-server bind so the address ":"+testProbePort binds port 0.
func kernelAssignedPort(listen func(string, http.Handler) (*health.Server, error)) func(string, http.Handler) (*health.Server, error) {
	return func(addr string, h http.Handler) (*health.Server, error) {
		return listen(porttest.Rewrite(addr), h)
	}
}

// boundProbePort makes the next run report the port its probe server bound; the kernel assigns it
// at the one bind the service performs. The returned func waits for that port.
func boundProbePort(t *testing.T) func() string {
	t.Helper()
	bound := porttest.NewBound()
	old := listen
	listen = func(addr string, h http.Handler) (*health.Server, error) {
		srv, err := old(addr, h)
		if err == nil {
			bound.Record(srv.Addr())
		}
		return srv, err
	}
	t.Cleanup(func() { listen = old })
	return func() string { t.Helper(); return bound.Wait(t, "probe server") }
}

// probeStatus is the status of GET path on the probe server, 0 while it does not answer.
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

func testEnv(k string) string {
	switch k {
	case "DB_URL":
		return testDBURL
	case "RABBITMQ_URL":
		return testRabbitURL
	case "AUTH_ISSUER_URL":
		return testIssuer.URL
	case "AUTH_AUDIENCE":
		return apiauthtest.Audience
	}
	return ""
}

func envWith(overrides map[string]string) func(string) string {
	return func(k string) string {
		if v, ok := overrides[k]; ok {
			return v
		}
		return testEnv(k)
	}
}

func TestRun_RequiredAndInvalidConfiguration(t *testing.T) {
	err := run(context.Background(), func(string) string { return "" })
	assert.EqualError(t, err, "DB_URL environment variable is required")

	err = run(context.Background(), func(k string) string {
		if k == "DB_URL" {
			return "postgres://unreachable.invalid/db"
		}
		return ""
	})
	assert.EqualError(t, err, "RABBITMQ_URL environment variable is required")

	err = run(context.Background(), envWith(map[string]string{"HTTP_PORT": "0"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid HTTP_PORT")

	err = run(context.Background(), envWith(map[string]string{"NOTIFICATION_CHANNEL": "sms"}))
	assert.EqualError(t, err, `NOTIFICATION_CHANNEL must be "log" or "smtp", got "sms"`)
	err = run(context.Background(), envWith(map[string]string{"NOTIFICATION_CHANNEL": "smtp"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SMTP_ADDR")
}

func TestChannelSettings_LogByDefaultSMTPWhenAsked(t *testing.T) {
	env := func(kv map[string]string) func(string) string { return func(k string) string { return kv[k] } }
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))

	for _, name := range []string{"", "log"} {
		c, err := channelSettingsFromEnv(env(map[string]string{"NOTIFICATION_CHANNEL": name}))
		require.NoError(t, err)
		assert.Equal(t, domain.ChannelLog, c.messageType)
		assert.IsType(t, &channel.Log{}, c.build(logger, nil))
	}
	c, err := channelSettingsFromEnv(env(map[string]string{
		"NOTIFICATION_CHANNEL": "smtp", "SMTP_ADDR": "smtp.example:587", "SMTP_FROM": "noreply@shop.example"}))
	require.NoError(t, err)
	assert.Equal(t, domain.ChannelEmail, c.messageType)
	assert.IsType(t, &channel.Email{}, c.build(logger, nil))
}

func TestRun_BadDatabaseURL(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"DB_URL": "postgres://u:p@localhost:5432/d?sslmode=bogus&connect_timeout=1"}))
	require.Error(t, err)
}

func TestRun_FailsWhenTheDatabaseIsUnreachable(t *testing.T) {
	origMigrate := migrate
	defer func() { migrate = origMigrate }()
	migrate = func(string) error { return errors.New("migration refused") }

	err := run(context.Background(), testEnv)

	assert.EqualError(t, err, "migration refused")
}

func TestRun_RabbitDialFails(t *testing.T) {
	orig := dialRabbit
	dialRabbit = func(string) (*amqp.Connection, error) { return nil, errors.New("broker down") }
	defer func() { dialRabbit = orig }()

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "engagement_dial")}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
}

func TestRun_FailsWhenTheHTTPPortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	err = run(context.Background(), envWith(map[string]string{"HTTP_PORT": port, "DB_URL": newDatabase(t, "engagement_port")}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to start http server")
}

var dbCounter atomic.Int64

// newDatabase creates an empty, uniquely named database on the test Postgres and returns its URL;
// it is dropped on cleanup.
func newDatabase(t *testing.T, prefix string) string {
	t.Helper()
	name := fmt.Sprintf("%s_%d_%d", prefix, dbCounter.Add(1), time.Now().UnixNano())
	admin, err := gorm.Open(gormPostgres.Open(testDBURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := admin.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	t.Cleanup(func() { _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error })
	return strings.Replace(testDBURL, "/engagement_db?", "/"+name+"?", 1)
}

// fakeConsumer fails Subscribe on a chosen call (counted across all consumers).
type fakeConsumer struct{ calls, failOn *int }

// closeCounter counts the Close calls of the consumers it hands out, to see that a failed setup
// closes the consumers it already created.
type closeCounter struct{ closed *int }

func (c closeCounter) Subscribe(string, prabbit.ConsumerHandler) error { return nil }
func (c closeCounter) Close() error                                    { *c.closed++; return nil }

func (f fakeConsumer) Subscribe(string, prabbit.ConsumerHandler) error {
	*f.calls++
	if *f.calls == *f.failOn {
		return errors.New("bind refused")
	}
	return nil
}
func (fakeConsumer) Close() error { return nil }

// billFailer is a fakeConsumer that counts its Close calls.
type billFailer struct {
	fakeConsumer
	closed *int
}

func (b billFailer) Close() error { *b.closed++; return nil }

// withAppointments turns the appointment notification consumer on, as the deployment does.
func withAppointments(getEnv func(string) string) func(string) string {
	return func(k string) string {
		if k == appointmentQueueEnv {
			return defaultAppointmentQueue
		}
		return getEnv(k)
	}
}

func TestRun_ConsumerFailures(t *testing.T) {
	env := func(t *testing.T) func(string) string {
		return envWith(map[string]string{"DB_URL": newDatabase(t, "engagement_consumer")})
	}
	t.Run("create consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return nil, errors.New("channel refused")
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.customer.engagement")
	})

	t.Run("create the bill consumer", func(t *testing.T) {
		closed, created := 0, 0
		orig := newConsumerFunc
		newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			created++
			if queue == "q.customer.engagement.bills" {
				return nil, errors.New("channel refused")
			}
			return closeCounter{closed: &closed}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.customer.engagement.bills")
		assert.Positive(t, created)
		assert.Positive(t, closed, "the order consumer made before it is closed again")
	})

	t.Run("subscribe evt.bill.issued", func(t *testing.T) {
		calls, failOn, closed := 0, 6, 0
		orig := newConsumerFunc
		newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == "q.customer.engagement.bills" {
				return billFailer{fakeConsumer{calls: &calls, failOn: &failOn}, &closed}, nil
			}
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.customer.engagement.bills to evt.bill.issued")
		assert.Positive(t, closed, "the bill consumer is closed again")
	})

	t.Run("create the appointment consumer", func(t *testing.T) {
		closed := 0
		orig := newConsumerFunc
		newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == "q.customer.engagement.appointments" {
				return nil, errors.New("channel refused")
			}
			return closeCounter{closed: &closed}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), withAppointments(env(t)))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.customer.engagement.appointments")
		assert.Equal(t, 2, closed, "the order and bill consumers made before it are closed again")
	})

	for failOn, key := range map[int]string{7: "evt.appointment.booked", 8: "evt.workorder.completed"} {
		t.Run("subscribe "+key, func(t *testing.T) {
			calls, failOn, closed := 0, failOn, 0
			orig := newConsumerFunc
			newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
				if queue == "q.customer.engagement.appointments" {
					return billFailer{fakeConsumer{calls: &calls, failOn: &failOn}, &closed}, nil
				}
				return fakeConsumer{calls: &calls, failOn: &failOn}, nil
			}
			defer func() { newConsumerFunc = orig }()

			err := run(context.Background(), withAppointments(env(t)))

			require.Error(t, err)
			assert.Contains(t, err.Error(), "failed to subscribe q.customer.engagement.appointments to "+key)
			assert.Positive(t, closed, "the appointment consumer is closed again")
		})
	}

	for failOn, key := range map[int]string{
		1: "evt.order.management.created", 2: "evt.order.management.completed", 3: "evt.order.management.held",
		4: "evt.order.management.cancelled", 5: "evt.order.management.reviewed",
	} {
		t.Run("subscribe "+key, func(t *testing.T) {
			calls, failOn := 0, failOn
			orig := newConsumerFunc
			newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
				return fakeConsumer{calls: &calls, failOn: &failOn}, nil
			}
			defer func() { newConsumerFunc = orig }()

			err := run(context.Background(), env(t))

			require.Error(t, err)
			assert.Contains(t, err.Error(), "failed to subscribe q.customer.engagement to "+key)
		})
	}
}

func TestRun_ServesProbesAndShutsDown(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"HTTP_PORT": testProbePort, "DB_URL": newDatabase(t, "engagement_probe")}))
	}()
	port := probePort()

	waitProbe(t, port, "/healthz", http.StatusOK)
	waitProbe(t, port, "/readyz", http.StatusOK)
	cancel()
	require.NoError(t, <-done)
}

func TestMain_RunsUntilSignalled(t *testing.T) {
	t.Setenv("DB_URL", newDatabase(t, "engagement_main"))
	t.Setenv("RABBITMQ_URL", testRabbitURL)
	t.Setenv("AUTH_ISSUER_URL", testIssuer.URL)
	t.Setenv("AUTH_AUDIENCE", apiauthtest.Audience)
	t.Setenv("HTTP_PORT", testProbePort)
	go func() {
		time.Sleep(1500 * time.Millisecond)
		if p, err := os.FindProcess(os.Getpid()); err == nil {
			_ = p.Signal(os.Interrupt)
		}
	}()

	main()
}

func TestMain_FatalErrorExitsWithOne(t *testing.T) {
	t.Setenv("DB_URL", "")
	code := -1
	orig := exit
	exit = func(c int) { code = c }
	defer func() { exit = orig }()

	main()

	assert.Equal(t, 1, code, "main must exit non-zero when run fails")
}

// TestRun_EndToEnd drives the real wiring: the order events published to ex.domain.order are
// consumed, each order gets one order-created and one order-completed notification, its points
// are accrued once, and everything is readable through the REST API. Redelivered and duplicated
// events change nothing.
func TestRun_EndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "engagement_e2e")
	orderID, sagaID, customer := uuid.NewString(), uuid.NewString(), "cust-"+uuid.NewString()
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + probePort()

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	publish := func(key string, payload map[string]any) {
		require.NoError(t, pub.Publish(context.Background(), "ex.domain.order", key, payload))
	}
	created := map[string]any{"sagaId": sagaID, "orderId": orderID, "customerId": customer}
	completed := map[string]any{
		"sagaId": sagaID, "orderId": orderID, "cartId": uuid.NewString(), "customerId": customer,
		"items": []map[string]any{
			{"id": "i1", "offeringId": "off-1", "quantity": 2, "unitAmount": 49.99, "currency": "EUR",
				"itemPrice": []map[string]any{{"priceType": "recurring", "unitPrice": 49.99, "taxRate": 0, "currency": "EUR"}, {"priceType": "oneTime", "unitPrice": 99}}},
			{"id": "i2", "offeringId": "off-2", "unitAmount": 10, "currency": "EUR",
				"itemPrice": []map[string]any{{"priceType": "recurring", "unitPrice": 10, "taxRate": 0, "currency": "EUR"}}},
		},
	}
	getJSON := func(path string, out any) http.Header {
		resp, err := apiGet(base + path)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, json.NewDecoder(resp.Body).Decode(out))
		return resp.Header
	}
	messages := func() []map[string]any {
		var out []map[string]any
		getJSON("/tmf-api/communicationManagement/v4/communicationMessage?receiver.id="+customer, &out)
		return out
	}
	accounts := func() []map[string]any {
		var out []map[string]any
		getJSON("/tmf-api/loyaltyManagement/v4/loyaltyAccount?relatedParty.id="+customer, &out)
		return out
	}

	// The queue is bound by the consumer asynchronously: an event published before that is dropped,
	// so the events are republished until both notifications exist (every step is idempotent).
	require.Eventually(t, func() bool {
		publish("evt.order.management.created", created)
		publish("evt.order.management.completed", completed)
		return len(messages()) == 2 && len(accounts()) == 1
	}, 30*time.Second, 500*time.Millisecond, "the notifications and the account were not created")

	// Duplicates and redeliveries change nothing.
	for i := 0; i < 3; i++ {
		publish("evt.order.management.created", created)
		publish("evt.order.management.completed", completed)
	}
	// An event of another type is not consumed.
	publish(prabbit.EvtOrderSagaStatusChanged, map[string]any{"orderId": orderID, "status": "COMPLETED"})
	time.Sleep(2 * time.Second)

	got := messages()
	require.Len(t, got, 2, "one notification per order and type, however often the events are delivered")
	byType := map[string]map[string]any{}
	for _, m := range got {
		byType[m["type"].(string)] = m
	}
	require.Contains(t, byType, "orderCreated")
	require.Contains(t, byType, "orderCompleted")
	for _, m := range got {
		assert.Equal(t, "completed", m["state"], "the mock channel took it")
		assert.Equal(t, "log", m["messageType"])
		assert.NotEmpty(t, m["sendTime"])
		assert.Equal(t, []any{map[string]any{"name": "orderId", "value": orderID}}, m["characteristic"])
	}

	acc := accounts()
	require.Len(t, acc, 1)
	assert.Equal(t, map[string]any{"amount": float64(109), "unit": "point"}, acc[0]["balance"],
		"floor(2 x 49.99 + 10) = 109 points, once: the one-time fee earns nothing")
	var one map[string]any
	getJSON(acc[0]["href"].(string), &one)
	assert.Equal(t, acc[0]["id"], one["id"])
	var msg map[string]any
	getJSON(byType["orderCreated"]["href"].(string), &msg)
	assert.Equal(t, "orderCreated", msg["type"])

	// Held, cancelled and rejected orders. The held, cancelled and reviewed events carry the order's
	// customerId (a held order has no earlier message to resolve it from). Results that change nothing for the
	// customer (an approval, a repeated cancel, an unknown order) send nothing.
	cancelOrder, heldOrder := uuid.NewString(), uuid.NewString()
	createdCancel := map[string]any{"sagaId": sagaID, "orderId": cancelOrder, "customerId": customer}
	cancelled := map[string]any{"sagaId": sagaID, "orderId": cancelOrder, "customerId": customer, "result": "cancelled"}
	held := map[string]any{"sagaId": sagaID, "orderId": heldOrder, "customerId": customer, "reasons": []string{"credit"}}
	rejected := map[string]any{"sagaId": sagaID, "orderId": heldOrder, "customerId": customer, "decision": "rejected", "result": "applied"}
	require.Eventually(t, func() bool {
		publish("evt.order.management.created", createdCancel)
		publish("evt.order.management.cancelled", cancelled)
		publish("evt.order.management.held", held)
		publish("evt.order.management.reviewed", rejected)
		return len(messages()) == 6
	}, 30*time.Second, 500*time.Millisecond, "the cancelled, held and rejected notifications were not created")
	for i := 0; i < 2; i++ {
		publish("evt.order.management.cancelled", map[string]any{"orderId": cancelOrder, "result": "already_cancelled"})
		publish("evt.order.management.cancelled", map[string]any{"orderId": uuid.NewString(), "result": "not_found"})
		publish("evt.order.management.reviewed", map[string]any{"orderId": heldOrder, "decision": "approved", "result": "applied"})
		publish("evt.order.management.reviewed", map[string]any{"orderId": heldOrder, "decision": "rejected", "result": "conflict"})
		publish("evt.order.management.held", held)
	}
	time.Sleep(2 * time.Second)
	types := map[string]int{}
	for _, m := range messages() {
		types[m["type"].(string)]++
		assert.Equal(t, "completed", m["state"])
	}
	assert.Equal(t, map[string]int{
		"orderCreated": 2, "orderCompleted": 1, "orderCancelled": 1, "orderHeld": 1, "orderRejected": 1,
	}, types)

	var otherCustomer []map[string]any
	getJSON("/tmf-api/communicationManagement/v4/communicationMessage?receiver.id=someone-else", &otherCustomer)
	assert.Empty(t, otherCustomer)

	// The ledger and the reversal. A second order completes (10 points), then is cancelled after
	// completion: its points are taken back once, however often the cancel is delivered, and a
	// repeated cancel (already_cancelled) takes nothing more.
	order2 := uuid.NewString()
	completed2 := map[string]any{"sagaId": sagaID, "orderId": order2, "customerId": customer,
		"items": []map[string]any{{"id": "i1", "unitAmount": 10, "currency": "EUR", "itemPrice": []map[string]any{{"priceType": "recurring", "unitPrice": 10, "taxRate": 0}}}}}
	ledger := func() []map[string]any {
		var out []map[string]any
		getJSON("/tmf-api/loyaltyManagement/v4/loyaltyTransaction?relatedParty.id="+customer, &out)
		return out
	}
	balance := func() float64 {
		return accounts()[0]["balance"].(map[string]any)["amount"].(float64)
	}
	require.Eventually(t, func() bool {
		publish("evt.order.management.completed", completed2)
		return balance() == 119
	}, 30*time.Second, 500*time.Millisecond, "the second order did not accrue")
	require.Len(t, ledger(), 2)

	cancel2 := map[string]any{"sagaId": sagaID, "orderId": order2, "customerId": customer, "result": "cancelled"}
	require.Eventually(t, func() bool {
		publish("evt.order.management.cancelled", cancel2)
		return balance() == 109
	}, 30*time.Second, 500*time.Millisecond, "the cancelled order's points were not reversed")
	for i := 0; i < 3; i++ {
		publish("evt.order.management.cancelled", cancel2)
		publish("evt.order.management.cancelled", map[string]any{"orderId": order2, "result": "already_cancelled"})
	}
	time.Sleep(2 * time.Second)
	assert.EqualValues(t, 109, balance(), "reversed once")
	entries := ledger()
	require.Len(t, entries, 3, "two accruals and one reversal")
	assert.Equal(t, "reversal", entries[0]["transactionType"], "newest first")
	assert.Equal(t, map[string]any{"amount": float64(-10), "unit": "point"}, entries[0]["points"])
}

func TestRulesFromEnv(t *testing.T) {
	env := func(vars map[string]string) func(string) string {
		return func(k string) string { return vars[k] }
	}
	for name, tc := range map[string]struct {
		vars map[string]string
		want domain.Rules
	}{
		"defaults":    {nil, domain.Rules{}},
		"never":       {map[string]string{"LOYALTY_POINTS_EXPIRY_DAYS": "0"}, domain.Rules{}},
		"expiry":      {map[string]string{"LOYALTY_POINTS_EXPIRY_DAYS": "365"}, domain.Rules{ExpiryDays: 365}},
		"the maximum": {map[string]string{"LOYALTY_POINTS_EXPIRY_DAYS": "3650"}, domain.Rules{ExpiryDays: 3650}},
		"point value": {map[string]string{"LOYALTY_POINT_VALUE": "0.025"}, domain.Rules{PointValueMicro: 25_000}},
		"whole value": {map[string]string{"LOYALTY_POINT_VALUE": "1000"}, domain.Rules{PointValueMicro: 1_000_000_000}},
		"smallest":    {map[string]string{"LOYALTY_POINT_VALUE": "0.000001"}, domain.Rules{PointValueMicro: 1}},
		"share":       {map[string]string{"LOYALTY_REDEEM_MAX_SHARE": "0.3333"}, domain.Rules{MaxShareBP: 3333}},
		"all of it":   {map[string]string{"LOYALTY_REDEEM_MAX_SHARE": "1"}, domain.Rules{MaxShareBP: 10_000}},
		"one bp":      {map[string]string{"LOYALTY_REDEEM_MAX_SHARE": "0.0001"}, domain.Rules{MaxShareBP: 1}},
		"everything": {
			map[string]string{"LOYALTY_POINTS_EXPIRY_DAYS": "30", "LOYALTY_POINT_VALUE": "0.02", "LOYALTY_REDEEM_MAX_SHARE": "0.25"},
			domain.Rules{ExpiryDays: 30, PointValueMicro: 20_000, MaxShareBP: 2_500},
		},
	} {
		got, err := rulesFromEnv(env(tc.vars))
		require.NoError(t, err, name)
		assert.Equal(t, tc.want, got, name)
	}
	for name, tc := range map[string]struct{ key, value string }{
		"text days":        {"LOYALTY_POINTS_EXPIRY_DAYS", "soon"},
		"negative days":    {"LOYALTY_POINTS_EXPIRY_DAYS", "-1"},
		"too many days":    {"LOYALTY_POINTS_EXPIRY_DAYS", "3651"},
		"zero value":       {"LOYALTY_POINT_VALUE", "0"},
		"text value":       {"LOYALTY_POINT_VALUE", "cheap"},
		"negative value":   {"LOYALTY_POINT_VALUE", "-0.01"},
		"seven decimals":   {"LOYALTY_POINT_VALUE", "0.0000001"},
		"huge value":       {"LOYALTY_POINT_VALUE", "1000.01"},
		"exponent":         {"LOYALTY_POINT_VALUE", "1e-2"},
		"zero share":       {"LOYALTY_REDEEM_MAX_SHARE", "0"},
		"over all of it":   {"LOYALTY_REDEEM_MAX_SHARE", "1.0001"},
		"a percentage":     {"LOYALTY_REDEEM_MAX_SHARE", "50%"},
		"finer than a bp":  {"LOYALTY_REDEEM_MAX_SHARE", "0.00005"},
		"fractions of bps": {"LOYALTY_REDEEM_MAX_SHARE", "0.333333"},
		"the retired one":  {"LOYALTY_POINTS_BASIS", "gross"},
		"even its default": {"LOYALTY_POINTS_BASIS", "net"},
	} {
		_, err := rulesFromEnv(env(map[string]string{tc.key: tc.value}))
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), tc.key, name)
	}

	err := run(context.Background(), envWith(map[string]string{"LOYALTY_REDEEM_MAX_SHARE": "2"}))
	assert.ErrorContains(t, err, "LOYALTY_REDEEM_MAX_SHARE", "a bad rule stops the start")
	err = run(context.Background(), envWith(map[string]string{"LOYALTY_POINTS_BASIS": "gross"}))
	assert.ErrorContains(t, err, "retired", "so does the old global basis")
}

func TestNewRPCClient_FailsWhenTheBrokerIsUnreachable(t *testing.T) {
	c, err := newRPCClient("amqp://nobody:nobody@127.0.0.1:1/")
	assert.Error(t, err)
	assert.Nil(t, c, "an error is not wrapped in a non-nil interface")
}

func TestRun_CustomerLookupClientFailsToStart(t *testing.T) {
	orig := newRPCClient
	newRPCClient = func(string) (rpcClient, error) { return nil, errors.New("rpc refused") }
	defer func() { newRPCClient = orig }()

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "engagement_rpc")}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
}

// The points basis follows the customer's type as Customer Management records it: an Individual
// (B2C) earns on the gross amount, an Organization (B2B) on the net one. A customer whose type
// cannot be told earns nothing and is not guessed at, but is still told the order is completed.
func TestRun_PointsBasisFollowsTheCustomerType(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "engagement_basis"), "HTTP_PORT": testProbePort}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + probePort()
	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	get := func(path string, out any) {
		resp, err := apiGet(base + path)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, json.NewDecoder(resp.Body).Decode(out))
	}
	balance := func(customer string) float64 {
		var accounts []map[string]any
		get("/tmf-api/loyaltyManagement/v4/loyaltyAccount?relatedParty.id="+customer, &accounts)
		if len(accounts) == 0 {
			return -1
		}
		return accounts[0]["balance"].(map[string]any)["amount"].(float64)
	}
	completedMessages := func(customer string) int {
		var msgs []map[string]any
		get("/tmf-api/communicationManagement/v4/communicationMessage?receiver.id="+customer, &msgs)
		return len(msgs)
	}
	// One order of 100.00 net a month at 25% VAT: 125.00 gross.
	complete := func(customer, orderID string) {
		require.NoError(t, pub.Publish(context.Background(), "ex.domain.order", "evt.order.management.completed", map[string]any{
			"sagaId": uuid.NewString(), "orderId": orderID, "customerId": customer,
			"items": []map[string]any{{"id": "i1", "quantity": 1, "currency": "EUR",
				"itemPrice": []map[string]any{{"priceType": "recurring", "unitPrice": 100, "taxRate": 0.25, "currency": "EUR"}}}},
		}))
	}

	b2c, b2b := "cust-"+uuid.NewString(), "org-"+uuid.NewString()
	order1, order2 := uuid.NewString(), uuid.NewString()
	require.Eventually(t, func() bool {
		complete(b2c, order1)
		complete(b2b, order2)
		return balance(b2c) > 0 && balance(b2b) > 0
	}, 30*time.Second, 500*time.Millisecond, "the orders did not accrue")
	assert.EqualValues(t, 125, balance(b2c), "B2C: the VAT-inclusive amount")
	assert.EqualValues(t, 100, balance(b2b), "B2B: the net amount")

	// A B2C item whose VAT rate is unknown (no taxRate, or unitAmount only) is never credited on a
	// guess of 0%: dead-lettered, nothing earned, the customer is still told. B2B stays net.
	for name, items := range map[string][]map[string]any{
		"no taxRate":      {{"id": "i1", "quantity": 1, "itemPrice": []map[string]any{{"priceType": "recurring", "unitPrice": 100}}}},
		"unitAmount only": {{"id": "i1", "quantity": 1, "unitAmount": 100, "currency": "EUR"}},
	} {
		customer, order := "cust-"+uuid.NewString(), uuid.NewString()
		require.Eventually(t, func() bool {
			require.NoError(t, pub.Publish(context.Background(), "ex.domain.order", "evt.order.management.completed", map[string]any{
				"sagaId": uuid.NewString(), "orderId": order, "customerId": customer, "items": items}))
			return completedMessages(customer) == 1
		}, 30*time.Second, 500*time.Millisecond, "the customer was not told the order is completed: %s", name)
		time.Sleep(time.Second)
		assert.EqualValues(t, -1, balance(customer), "B2C %s: no points on an unknown VAT rate", name)
		b2bCustomer, b2bOrder := "org-"+uuid.NewString(), uuid.NewString()
		require.Eventually(t, func() bool {
			require.NoError(t, pub.Publish(context.Background(), "ex.domain.order", "evt.order.management.completed", map[string]any{
				"sagaId": uuid.NewString(), "orderId": b2bOrder, "customerId": b2bCustomer, "items": items}))
			return balance(b2bCustomer) > 0
		}, 30*time.Second, 500*time.Millisecond, "B2B %s did not accrue", name)
		assert.EqualValues(t, 100, balance(b2bCustomer), "B2B %s stays net", name)
	}

	// Not guessed at: unknown to Customer Management, another party type, none recorded.
	for _, customer := range []string{"ghost-" + uuid.NewString(), "robot-" + uuid.NewString(), "blank-" + uuid.NewString()} {
		order := uuid.NewString()
		require.Eventually(t, func() bool {
			complete(customer, order)
			return completedMessages(customer) == 1
		}, 30*time.Second, 500*time.Millisecond, "the customer was not told the order is completed: %s", customer)
		time.Sleep(time.Second)
		assert.EqualValues(t, -1, balance(customer), "no points for %s", customer)
	}
}

// sweeper is an Engagement whose only working method is ExpirePoints.
type sweeper struct {
	ports.Engagement
	calls atomic.Int64
	err   error
	took  int64
}

func (s *sweeper) ExpirePoints(context.Context) (int64, error) {
	s.calls.Add(1)
	return s.took, s.err
}

func TestSweepExpiry_RunsEveryIntervalUntilCancelledAndSurvivesFailures(t *testing.T) {
	for name, sw := range map[string]*sweeper{
		"points taken": {took: 5}, "nothing due": {}, "a failing sweep": {err: errors.New("db down")},
	} {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { sweepExpiry(ctx, sw, 5*time.Millisecond); close(done) }()
		require.Eventually(t, func() bool { return sw.calls.Load() >= 3 }, 10*time.Second, 5*time.Millisecond, name)
		cancel()
		<-done
	}
}

func TestRun_StartsNoExpirySweepWithoutAnExpiryPeriod(t *testing.T) {
	var started atomic.Int64
	old := startSweep
	startSweep = func(context.Context, ports.Engagement, time.Duration) { started.Add(1) }
	defer func() { startSweep = old }()
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "engagement_nosweep"), "HTTP_PORT": testProbePort}))
	}()
	waitProbe(t, probePort(), "/readyz", http.StatusOK)
	cancel()
	require.NoError(t, <-done)
	assert.Zero(t, started.Load(), "points never expire by default: nothing to sweep")
}

func TestRun_ExpiresPointsWhenAnExpiryPeriodIsConfigured(t *testing.T) {
	old := expirySweepInterval
	expirySweepInterval = 20 * time.Millisecond
	defer func() { expirySweepInterval = old }()
	dbURL := newDatabase(t, "engagement_expiry")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort, "LOYALTY_POINTS_EXPIRY_DAYS": "30"}))
	}()
	port := probePort()
	waitProbe(t, port, "/readyz", http.StatusOK)

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	require.NoError(t, db.Exec(`INSERT INTO loyalty_accounts (id, customer_id, balance) VALUES (?, 'c-exp', 12)`, uuid.NewString()).Error)
	require.NoError(t, db.Exec(`INSERT INTO loyalty_transactions (id, customer_id, type, points, remaining, order_id, expires_at, created_at)
		VALUES (?, 'c-exp', 'accrual', 12, 12, ?, now() - interval '1 day', now() - interval '31 days')`, uuid.NewString(), uuid.NewString()).Error)

	require.Eventually(t, func() bool {
		var balance int64
		return db.Raw(`SELECT balance FROM loyalty_accounts WHERE customer_id = 'c-exp'`).Scan(&balance).Error == nil && balance == 0
	}, 30*time.Second, 50*time.Millisecond, "the sweep did not expire the due points")
	cancel()
	require.NoError(t, <-done)
}

// The production failure: the broker drops the service's connections while it runs. The consumer
// is rebuilt on the reconnected connection and readiness follows the outage. Runs against a broker
// this test owns: close_all_connections drops every client connection on it.
func TestRun_ResumesConsumingAfterBrokerConnectionLoss(t *testing.T) {
	ctx := context.Background()
	rmq, err := rabbitmq.Run(ctx, "rabbitmq:3.12-management-alpine")
	require.NoError(t, err)
	t.Cleanup(func() { _ = rmq.Terminate(ctx) })
	url, err := rmq.AmqpURL(ctx)
	require.NoError(t, err)
	require.NoError(t, awaitBroker(url, brokerReadyTimeout), "rabbitmq container started but the broker is not ready")

	oldDelay := rabbitRetryDelay
	rabbitRetryDelay = 750 * time.Millisecond
	t.Cleanup(func() { rabbitRetryDelay = oldDelay })
	probePort := boundProbePort(t)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(runCtx, envWith(map[string]string{
			"DB_URL": newDatabase(t, "engagement_loss"), "RABBITMQ_URL": url, "HTTP_PORT": testProbePort,
		}))
	}()
	port := probePort()

	consumers := func() int {
		conn, err := amqp.Dial(url)
		if err != nil {
			return -1
		}
		defer func() { _ = conn.Close() }()
		ch, err := conn.Channel()
		if err != nil {
			return -1
		}
		q, err := ch.QueueDeclarePassive("q.customer.engagement", true, false, false, false, nil)
		if err != nil {
			return -1
		}
		_ = ch.Close()
		return q.Consumers
	}
	waitConsumers := func() {
		t.Helper()
		require.Eventually(t, func() bool { return consumers() == 1 }, 60*time.Second, 200*time.Millisecond,
			"the engagement queue must have a consumer")
	}

	waitConsumers()
	waitProbe(t, port, "/readyz", http.StatusOK)

	code, _, err := rmq.Exec(ctx, []string{"rabbitmqctl", "close_all_connections", "test"})
	require.NoError(t, err)
	require.Equal(t, 0, code)

	waitProbe(t, port, "/readyz", http.StatusServiceUnavailable)
	assert.Equal(t, http.StatusOK, probeStatus(port, "/healthz"), "a broker outage must not make the orchestrator kill the pod")
	waitConsumers()
	waitProbe(t, port, "/readyz", http.StatusOK)

	cancel()
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("run did not stop after the context was cancelled")
	}
}

// TestRun_EndToEnd_BillIssuedNotifiesOncePerBill drives the real wiring with the real broker: the
// bill event published to ex.domain.billing produces exactly one notification at the channel (the
// log stand-in), however often it is redelivered, and a second bill gets its own.
func TestRun_EndToEnd_BillIssuedNotifiesOncePerBill(t *testing.T) {
	dbURL := newDatabase(t, "engagement_bills")
	customer := "cust-" + uuid.NewString()
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + probePort()
	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	publish := func(payload any) {
		require.NoError(t, pub.Publish(context.Background(), "ex.domain.billing", prabbit.EvtBillIssued, payload))
	}
	messages := func() []map[string]any {
		resp, err := apiGet(base + "/tmf-api/communicationManagement/v4/communicationMessage?receiver.id=" + customer)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out []map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return out
	}
	billID := uuid.NewString()
	bill := map[string]any{
		"billId": billID, "billingAccountId": customer, "customerId": customer, "period": "2026-12", "currency": "EUR",
		"gross": "349.78", "amountDue": "217.80", "billDate": "2026-12-25T10:00:00Z",
	}

	// The queue is bound by the consumer asynchronously: an event published before that is dropped,
	// so it is republished until the notification exists (the handler is idempotent).
	require.Eventually(t, func() bool { publish(bill); return len(messages()) == 1 }, 30*time.Second, 500*time.Millisecond)
	for i := 0; i < 4; i++ {
		publish(bill)
	}
	// A poisoned event is dead-lettered, not retried into a notification; another bill is told too.
	publish(map[string]any{"billId": "nope", "customerId": customer})
	second := map[string]any{}
	for k, v := range bill {
		second[k] = v
	}
	second["billId"] = uuid.NewString()
	publish(second)
	// A bill that owes the customer money (credit lines, e.g. an ended product) is published with
	// amounts clamped to 0.00 and the extra field creditBalance: it is accepted, not dead-lettered.
	third := map[string]any{}
	for k, v := range bill {
		third[k] = v
	}
	third["billId"], third["gross"], third["amountDue"], third["creditBalance"] = uuid.NewString(), "0.00", "0.00", "7.74"
	publish(third)
	require.Eventually(t, func() bool { return len(messages()) == 3 }, 30*time.Second, 200*time.Millisecond)
	time.Sleep(2 * time.Second)

	got := messages()
	require.Len(t, got, 3, "one notification per bill, however often the event is delivered")
	byBill := map[string]map[string]any{}
	for _, m := range got {
		assert.Equal(t, "billIssued", m["type"])
		assert.Equal(t, "completed", m["state"], "the channel took it")
		assert.NotEmpty(t, m["sendTime"])
		chars := m["characteristic"].([]any)
		require.Len(t, chars, 1)
		byBill[chars[0].(map[string]any)["value"].(string)] = m
	}
	require.Contains(t, byBill, billID)
	assert.Contains(t, byBill[billID]["content"], "217.80 EUR")
	assert.Contains(t, byBill[billID]["content"], billID)
	assert.Contains(t, byBill[third["billId"].(string)]["content"], "0.00 EUR", "a credit-only bill is accepted and tells the clamped amount due")
}

// An order of a customer Customer Management does not know, and a B2C order of unknown VAT, are
// dead-lettered; the operator lists them with their reasons, is refused while the cause stands,
// and replays them once it is fixed: credited once, on the customer's type at replay time.
func TestRun_OperatorReplaysDeadLetteredCompletedOrders(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "engagement_replay"), "HTTP_PORT": testProbePort}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + probePort()
	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	operator := token("op-1", "loyalty:replay:any", "loyalty:read:any")
	call := func(method, path string, out any) int {
		req, err := http.NewRequest(method, base+path, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+operator)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		if out != nil {
			require.NoError(t, json.NewDecoder(resp.Body).Decode(out))
		}
		return resp.StatusCode
	}
	reasonOf := func(order string) string {
		var list []map[string]any
		if call(http.MethodGet, "/engagement-api/v1/completedOrderDeadLetter?limit=500", &list) != http.StatusOK {
			return ""
		}
		for _, d := range list {
			if d["orderId"] == order {
				return d["reason"].(string)
			}
		}
		return ""
	}
	balance := func(customer string) float64 {
		var accounts []map[string]any
		resp, err := apiGet(base + "/tmf-api/loyaltyManagement/v4/loyaltyAccount?relatedParty.id=" + customer)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&accounts))
		if len(accounts) == 0 {
			return -1
		}
		return accounts[0]["balance"].(map[string]any)["amount"].(float64)
	}
	priced := []map[string]any{{"id": "i1", "quantity": 1, "currency": "EUR",
		"itemPrice": []map[string]any{{"priceType": "recurring", "unitPrice": 100, "taxRate": 0.25, "currency": "EUR"}}}}
	unknownVAT := []map[string]any{{"id": "i1", "quantity": 1, "unitAmount": 100, "currency": "EUR"}}
	publish := func(customer, order string, items []map[string]any) {
		require.NoError(t, pub.Publish(context.Background(), "ex.domain.order", "evt.order.management.completed", map[string]any{
			"sagaId": uuid.NewString(), "orderId": order, "customerId": customer, "items": items}))
	}

	ghost, ghostOrder := "ghost-"+uuid.NewString(), uuid.NewString()
	vat, vatOrder := "cust-"+uuid.NewString(), uuid.NewString()
	publish(ghost, ghostOrder, priced)
	publish(vat, vatOrder, unknownVAT)
	require.Eventually(t, func() bool { return reasonOf(ghostOrder) != "" && reasonOf(vatOrder) != "" },
		60*time.Second, 500*time.Millisecond, "the dead letters were not kept")
	assert.Equal(t, "unclassified_customer", reasonOf(ghostOrder))
	assert.Equal(t, "unknown_vat", reasonOf(vatOrder))

	var refusal map[string]string
	assert.Equal(t, http.StatusUnprocessableEntity, call(http.MethodPost, "/engagement-api/v1/completedOrderDeadLetter/"+ghostOrder+"/replay", &refusal))
	assert.Equal(t, "unclassified_customer", refusal["reason"], "still unknown: refused with the reason")
	assert.EqualValues(t, -1, balance(ghost))
	assert.Equal(t, http.StatusNotFound, call(http.MethodPost, "/engagement-api/v1/completedOrderDeadLetter/"+uuid.NewString()+"/replay", nil))

	// The operator fixes the customer (the order is gross for an Individual), and decides the other
	// customer is a business (net).
	fixedCustomers.Store(ghost, "Individual")
	fixedCustomers.Store(vat, "Organization")
	t.Cleanup(func() { fixedCustomers.Delete(ghost); fixedCustomers.Delete(vat) })
	var replay map[string]any
	require.Equal(t, http.StatusOK, call(http.MethodPost, "/engagement-api/v1/completedOrderDeadLetter/"+ghostOrder+"/replay", &replay))
	assert.Equal(t, true, replay["credited"])
	assert.Equal(t, "accrued", replay["state"])
	require.Equal(t, http.StatusOK, call(http.MethodPost, "/engagement-api/v1/completedOrderDeadLetter/"+vatOrder+"/replay", nil))
	assert.EqualValues(t, 125, balance(ghost), "B2C at replay time: gross")
	assert.EqualValues(t, 100, balance(vat), "B2B at replay time: net")

	require.Equal(t, http.StatusOK, call(http.MethodPost, "/engagement-api/v1/completedOrderDeadLetter/"+ghostOrder+"/replay", &replay))
	assert.Equal(t, false, replay["credited"], "a repeat is a no-op")
	assert.EqualValues(t, 125, balance(ghost))
}

// TestRun_EndToEnd_AppointmentNotificationsTellTheCustomerOncePerAppointment drives the real wiring
// with the real broker: evt.appointment.booked and evt.workorder.completed published to
// ex.domain.workforce produce one notification each per appointment, however often they are
// redelivered; the completion (which names no customer) is told to the customer of the booking.
func TestRun_EndToEnd_AppointmentNotificationsTellTheCustomerOncePerAppointment(t *testing.T) {
	dbURL := newDatabase(t, "engagement_appointments")
	customer := "cust-" + uuid.NewString()
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, withAppointments(envWith(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort})))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + probePort()
	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	publish := func(key string, payload any) {
		require.NoError(t, pub.Publish(context.Background(), "ex.domain.workforce", key, payload))
	}
	messages := func() []map[string]any {
		resp, err := apiGet(base + "/tmf-api/communicationManagement/v4/communicationMessage?receiver.id=" + customer)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out []map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return out
	}
	apptID := uuid.NewString()
	booked := map[string]any{"appointment": map[string]any{
		"id": apptID, "status": "confirmed", "technicianId": "t-1", "startDateTime": "2027-01-05T09:00:00Z",
		"endDateTime": "2027-01-05T11:00:00Z", "customerId": customer, "productOrderId": uuid.NewString(),
	}}
	completed := map[string]any{"workOrder": map[string]any{
		"id": uuid.NewString(), "state": "completed", "type": "installation", "appointmentId": apptID,
		"completionDate": "2027-01-05T10:30:00Z",
	}}

	// The queue is bound by the consumer asynchronously: an event published before that is dropped,
	// so it is republished until the notification exists (the handler is idempotent).
	require.Eventually(t, func() bool { publish("evt.appointment.booked", booked); return len(messages()) == 1 }, 30*time.Second, 500*time.Millisecond)
	for i := 0; i < 3; i++ {
		publish("evt.appointment.booked", booked)
		publish("evt.workorder.completed", completed)
	}
	// A poisoned event is dead-lettered, not retried into a notification.
	publish("evt.appointment.booked", map[string]any{"appointment": map[string]any{"id": "nope", "customerId": customer}})
	publish("evt.workorder.completed", map[string]any{"workOrder": map[string]any{"state": "inProgress", "appointmentId": apptID}})
	require.Eventually(t, func() bool { return len(messages()) == 2 }, 30*time.Second, 200*time.Millisecond)
	time.Sleep(2 * time.Second)

	got := messages()
	require.Len(t, got, 2, "one notification per appointment and type, however often the events are delivered")
	types := map[string]map[string]any{}
	for _, m := range got {
		assert.Equal(t, "completed", m["state"], "the channel took it")
		assert.Equal(t, []any{map[string]any{"name": "appointmentId", "value": apptID}}, m["characteristic"])
		types[m["type"].(string)] = m
	}
	require.Contains(t, types, "appointmentBooked")
	require.Contains(t, types, "appointmentCompleted")
	assert.Contains(t, types["appointmentBooked"]["content"], "2027-01-05T09:00:00Z")
}
