package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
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
	"tmf/pkg/outbox"
	"tmf/pkg/porttest"
	prabbit "tmf/pkg/rabbitmq"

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

// token mints a token of the test issuer: the customer claim and the scopes given.
func token(sub, customer string, scopes ...string) string {
	return testIssuer.Token(apiauthtest.Claims{Sub: sub, Customer: customer, Scopes: scopes})
}

// operatorToken holds the scope the API checks for every account: the token the helpers send.
func operatorToken() string { return token("test-operator", "", "charge:read:any") }

// sent is one event the fake publisher received.
type sent struct {
	Exchange, Key, Body string
}

// fakePublisher records what the outbox relay publishes; it stands in for the broker, whose
// ex.domain.billing exchange the test broker does not declare.
type fakePublisher struct {
	mu     sync.Mutex
	events []sent
}

func (f *fakePublisher) Publish(_ context.Context, exchange, key string, body any) error {
	raw, _ := json.Marshal(body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, sent{Exchange: exchange, Key: key, Body: string(raw)})
	return nil
}
func (f *fakePublisher) PublishToQueue(context.Context, string, string, any) error { return nil }
func (f *fakePublisher) DeclareTopicExchange(string, bool, bool, bool, bool) error { return nil }
func (f *fakePublisher) Close() error                                              { return nil }

func (f *fakePublisher) snapshot() []sent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sent(nil), f.events...)
}

// realNewPublisher is the service's own constructor, kept for the test of its failure.
var realNewPublisher func(string) (prabbit.Publisher, error)

// testPublisher is the broker stand-in of every test that does not swap its own.
var testPublisher = &fakePublisher{}

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests starts the containers and runs the tests. The containers are terminated by defers,
// so one that already started is cleaned up even when the other fails to start.
func runTests(m *testing.M) int {
	ctx := context.Background()

	var stopIssuer func()
	testIssuer, stopIssuer = apiauthtest.Start()
	defer stopIssuer()

	pgContainer, err := postgres.Run(ctx,
		"postgres:15",
		postgres.WithDatabase("rating_db"),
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

	defaultPort = testProbePort
	listen = kernelAssignedPort(listen)
	realNewPublisher = newPublisher
	newPublisher = func(string) (prabbit.Publisher, error) { return testPublisher, nil }
	return m.Run()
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

	err = run(context.Background(), envWith(map[string]string{"RATING_OUTBOX_RETENTION": "soon"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "RATING_OUTBOX_RETENTION")
}

func TestRun_FailsWhenThePublisherCannotBeCreated(t *testing.T) {
	orig := newPublisher
	newPublisher = func(string) (prabbit.Publisher, error) { return nil, errors.New("broker refused") }
	defer func() { newPublisher = orig }()

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "rating_pub")}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create publisher")
	assert.Contains(t, err.Error(), "broker refused")
}

func TestNewPublisher_FailsWhenTheBrokerIsUnreachable(t *testing.T) {
	// The real constructor, not the test stand-in: it must refuse an unreachable broker.
	_, err := realNewPublisher("amqp://guest:guest@127.0.0.1:1/")
	assert.Error(t, err)
}

func TestRun_StartsTheOutboxPruner(t *testing.T) {
	ran := make(chan struct{}, 1)
	orig, origInterval := runOutboxPruner, outboxPruneInterval
	runOutboxPruner = func(ctx context.Context, p *outbox.Pruner) { ran <- struct{}{}; <-ctx.Done() }
	defer func() { runOutboxPruner, outboxPruneInterval = orig, origInterval }()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"HTTP_PORT": testProbePort, "DB_URL": newDatabase(t, "rating_prune")}))
	}()
	select {
	case <-ran:
	case <-time.After(30 * time.Second):
		t.Fatal("the pruner was not started")
	}
	cancel()
	assert.NoError(t, <-done)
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

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "rating_dial")}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
}

func TestRun_FailsWhenTheHTTPPortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	err = run(context.Background(), envWith(map[string]string{"HTTP_PORT": port, "DB_URL": newDatabase(t, "rating_port")}))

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
	return strings.Replace(testDBURL, "/rating_db?", "/"+name+"?", 1)
}

// fakeConsumer fails Subscribe on a chosen call (counted across all consumers).
type fakeConsumer struct{ calls, failOn *int }

func (f fakeConsumer) Subscribe(string, prabbit.ConsumerHandler) error {
	*f.calls++
	if *f.calls == *f.failOn {
		return errors.New("bind refused")
	}
	return nil
}
func (fakeConsumer) Close() error { return nil }

func TestRun_ConsumerFailures(t *testing.T) {
	env := func(t *testing.T) func(string) string {
		return envWith(map[string]string{"DB_URL": newDatabase(t, "rating_consumer")})
	}
	t.Run("create consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return nil, errors.New("channel refused")
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.rating")
	})

	t.Run("subscribe", func(t *testing.T) {
		calls, failOn := 0, 1
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.rating to evt.order.management.completed")
	})
}

// The cancel consumer's own failures stop the service like the order consumer's do, and close the
// consumer already created.
func TestRun_CancelConsumerFailures(t *testing.T) {
	env := func(t *testing.T) func(string) string {
		return envWith(map[string]string{"DB_URL": newDatabase(t, "rating_cancel_consumer"), cancelQueueEnv: "q.rating.cancel"})
	}
	t.Run("create consumer", func(t *testing.T) {
		calls := 0
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			calls++
			if calls == 2 {
				return nil, errors.New("channel refused")
			}
			return fakeConsumer{calls: new(int), failOn: new(int)}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.rating.cancel")
	})

	t.Run("subscribe", func(t *testing.T) {
		calls, failOn := 0, 2
		orig := newConsumerFunc
		newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			return fakeConsumer{calls: &calls, failOn: &failOn}, nil
		}
		defer func() { newConsumerFunc = orig }()

		err := run(context.Background(), env(t))

		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to subscribe q.rating.cancel to evt.order.management.cancelled")
	})
}

func TestRun_ServesProbesAndShutsDown(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"HTTP_PORT": testProbePort, "DB_URL": newDatabase(t, "rating_probe")}))
	}()
	port := probePort()

	waitProbe(t, port, "/healthz", http.StatusOK)
	waitProbe(t, port, "/readyz", http.StatusOK)
	cancel()
	require.NoError(t, <-done)
}

func TestMain_RunsUntilSignalled(t *testing.T) {
	t.Setenv("DB_URL", newDatabase(t, "rating_main"))
	t.Setenv("RABBITMQ_URL", testRabbitURL)
	t.Setenv("HTTP_PORT", testProbePort)
	t.Setenv("AUTH_ISSUER_URL", testIssuer.URL)
	t.Setenv("AUTH_AUDIENCE", apiauthtest.Audience)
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

// TestRun_EndToEnd drives the real wiring: a completed order published to ex.domain.order is
// consumed, rated into one recurring and one one-time charge per priced item, and readable through
// the REST API. Redelivered and duplicated events change nothing; an order that cannot be rated
// creates nothing.
func TestRun_EndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "rating_e2e")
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
	completed := map[string]any{
		"sagaId": sagaID, "orderId": orderID, "cartId": uuid.NewString(), "customerId": customer,
		"items": []map[string]any{
			{"id": "i1", "offeringId": "off-1", "quantity": 2, "currency": "EUR", "itemPrice": []map[string]any{
				{"priceType": "recurring", "unitPrice": 49.99, "currency": "EUR", "taxRate": 0.2},
				{"priceType": "oneTime", "unitPrice": 99, "currency": "EUR", "taxRate": 0.1, "netAmount": 198, "taxAmount": 19.8}}},
			{"id": "i2", "offeringId": "off-2", "currency": "EUR", "itemPrice": []map[string]any{
				{"priceType": "recurring", "unitPrice": 10, "currency": "EUR", "taxRate": 0.2}}},
		},
	}
	getJSON := func(path string, out any) http.Header {
		req, err := http.NewRequest(http.MethodGet, base+path, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+operatorToken())
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NoError(t, json.NewDecoder(resp.Body).Decode(out))
		return resp.Header
	}
	charges := func() []map[string]any {
		var out []map[string]any
		getJSON("/tmf-api/customerBillManagement/v4/appliedCustomerBillingRate?billingAccount.id="+customer, &out)
		return out
	}

	// The queue is bound by the consumer asynchronously: an event published before that is dropped,
	// so the event is republished until its charges exist (rating is idempotent).
	require.Eventually(t, func() bool {
		publish("evt.order.management.completed", completed)
		return len(charges()) == 3
	}, 30*time.Second, 500*time.Millisecond, "the charges were not created")

	// Duplicates, redeliveries and events of other types change nothing; an order whose item cannot
	// be rated is dead-lettered whole, and one without a customer is dropped.
	for i := 0; i < 3; i++ {
		publish("evt.order.management.completed", completed)
	}
	publish("evt.order.management.created", completed)
	publish(prabbit.EvtOrderSagaStatusChanged, map[string]any{"orderId": orderID, "status": "COMPLETED"})
	badOrder := uuid.NewString()
	publish("evt.order.management.completed", map[string]any{"orderId": badOrder, "customerId": customer,
		"items": []map[string]any{{"id": "ok", "itemPrice": []map[string]any{{"priceType": "recurring", "unitPrice": 1, "currency": "EUR", "taxRate": 0}}}, {"id": "bad", "quantity": 0}}})
	publish("evt.order.management.completed", map[string]any{"orderId": uuid.NewString(), "items": completed["items"]})
	// An unknown rate (recurring entry without taxRate) is dead-lettered, never rated as 0% VAT; a
	// real 0 is stored with no VAT.
	unknownCustomer, zeroCustomer := uuid.NewString(), uuid.NewString()
	publish("evt.order.management.completed", map[string]any{"orderId": uuid.NewString(), "customerId": unknownCustomer,
		"items": []map[string]any{{"id": "u", "itemPrice": []map[string]any{{"priceType": "recurring", "unitPrice": 50, "currency": "EUR"}}}}})
	zeroOrder := map[string]any{"orderId": uuid.NewString(), "customerId": zeroCustomer,
		"items": []map[string]any{{"id": "z", "itemPrice": []map[string]any{{"priceType": "recurring", "unitPrice": 50, "currency": "EUR", "taxRate": 0}}}}}
	require.Eventually(t, func() bool {
		publish("evt.order.management.completed", zeroOrder)
		var out []map[string]any
		getJSON("/tmf-api/customerBillManagement/v4/appliedCustomerBillingRate?billingAccount.id="+zeroCustomer, &out)
		return len(out) == 1
	}, 30*time.Second, 500*time.Millisecond, "the 0% charge was not created")
	time.Sleep(2 * time.Second)
	var zeroCharges, unknownCharges []map[string]any
	getJSON("/tmf-api/customerBillManagement/v4/appliedCustomerBillingRate?billingAccount.id="+zeroCustomer, &zeroCharges)
	getJSON("/tmf-api/customerBillManagement/v4/appliedCustomerBillingRate?billingAccount.id="+unknownCustomer, &unknownCharges)
	require.Len(t, zeroCharges, 1)
	assert.Equal(t, 0.0, zeroCharges[0]["appliedTax"].([]any)[0].(map[string]any)["taxAmount"].(map[string]any)["value"])
	assert.Equal(t, 50.0, zeroCharges[0]["taxIncludedAmount"].(map[string]any)["value"])
	assert.Empty(t, unknownCharges, "an order whose recurring rate is unknown is not rated")

	// The relay published one charge-created event per stored charge to the billing exchange, and the
	// redeliveries above added none (the 0% order's charge is the fourth).
	chargeEvents := func(customerID string) []sent {
		var out []sent
		for _, ev := range testPublisher.snapshot() {
			if ev.Key == "evt.billing.charge.created" && strings.Contains(ev.Body, `"billingAccount":{"id":"`+customerID+`"`) {
				assert.Equal(t, "ex.domain.billing", ev.Exchange)
				out = append(out, ev)
			}
		}
		return out
	}
	require.Eventually(t, func() bool { return len(chargeEvents(customer)) == 3 }, 30*time.Second, 50*time.Millisecond)
	assert.Len(t, chargeEvents(zeroCustomer), 1)
	assert.Empty(t, chargeEvents(unknownCustomer), "an order that was not rated announces nothing")
	time.Sleep(2500 * time.Millisecond) // two relay polls: the redeliveries recorded no more events
	assert.Len(t, chargeEvents(customer), 3, "one event per charge, however often the order event is delivered")

	got := charges()
	require.Len(t, got, 3, "one charge per order item and type, however often the event is delivered")
	byKey := map[string]map[string]any{}
	for _, c := range got {
		chars := map[string]string{}
		for _, ch := range c["characteristic"].([]any) {
			m := ch.(map[string]any)
			chars[m["name"].(string)] = m["value"].(string)
		}
		assert.Equal(t, orderID, chars["orderId"])
		assert.Equal(t, false, c["isBilled"])
		assert.Equal(t, map[string]any{"id": customer, "@referredType": "BillingAccount"}, c["billingAccount"])
		byKey[chars["itemId"]+"/"+c["type"].(string)] = c
	}
	require.Contains(t, byKey, "i1/recurring")
	require.Contains(t, byKey, "i1/oneTime")
	require.Contains(t, byKey, "i2/recurring")
	amounts := func(c map[string]any) [3]any {
		return [3]any{c["taxExcludedAmount"].(map[string]any)["value"], c["appliedTax"].([]any)[0].(map[string]any)["taxAmount"].(map[string]any)["value"], c["taxIncludedAmount"].(map[string]any)["value"]}
	}
	assert.Equal(t, [3]any{99.98, 20.0, 119.98}, amounts(byKey["i1/recurring"]), "2 x 49.99 net, 20% VAT")
	assert.Equal(t, [3]any{198.0, 19.8, 217.8}, amounts(byKey["i1/oneTime"]), "the fee is a separate line with its own VAT")
	assert.Equal(t, [3]any{10.0, 2.0, 12.0}, amounts(byKey["i2/recurring"]))

	var one map[string]any
	getJSON(byKey["i1/oneTime"]["href"].(string), &one)
	assert.Equal(t, byKey["i1/oneTime"]["id"], one["id"])

	var other []map[string]any
	getJSON("/tmf-api/customerBillManagement/v4/appliedCustomerBillingRate?billingAccount.id=someone-else", &other)
	assert.Empty(t, other)
}

// A cancelled order: with the cancel queue named, every charge of the order is reversed once (kept,
// flagged reversedAt, announced), whatever the number of deliveries, and a cancel of an unknown
// order, a not_found result or an order with no charges changes nothing.
func TestRun_ReversesTheChargesOfACancelledOrder(t *testing.T) {
	dbURL := newDatabase(t, "rating_cancel_e2e")
	orderID, customer := uuid.NewString(), "cust-"+uuid.NewString()
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort, cancelQueueEnv: "q.rating.cancel"}))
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
	charges := func() []map[string]any {
		req, err := http.NewRequest(http.MethodGet, base+"/tmf-api/customerBillManagement/v4/appliedCustomerBillingRate?billingAccount.id="+customer, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+operatorToken())
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out []map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return out
	}
	reversed := func() int {
		n := 0
		for _, c := range charges() {
			for _, ch := range c["characteristic"].([]any) {
				if ch.(map[string]any)["name"] == "reversedAt" {
					n++
				}
			}
		}
		return n
	}
	reversedEvents := func() int {
		n := 0
		for _, ev := range testPublisher.snapshot() {
			if ev.Key == "evt.billing.charge.reversed" && strings.Contains(ev.Body, orderID) {
				assert.Equal(t, "ex.domain.billing", ev.Exchange)
				n++
			}
		}
		return n
	}
	completed := map[string]any{
		"sagaId": uuid.NewString(), "orderId": orderID, "customerId": customer,
		"items": []map[string]any{{"id": "i1", "offeringId": "off-1", "quantity": 1, "currency": "EUR", "itemPrice": []map[string]any{
			{"priceType": "recurring", "unitPrice": 10, "currency": "EUR", "taxRate": 0.2},
			{"priceType": "oneTime", "unitPrice": 5, "currency": "EUR", "taxRate": 0.2, "netAmount": 5, "taxAmount": 1}}}},
	}
	require.Eventually(t, func() bool {
		publish("evt.order.management.completed", completed)
		return len(charges()) == 2
	}, 30*time.Second, 500*time.Millisecond, "the charges were not created")

	// A cancel that is not of a cancelled order, and one of an order that was never rated, change nothing.
	publish("evt.order.management.cancelled", map[string]any{"orderId": orderID, "result": "not_found"})
	publish("evt.order.management.cancelled", map[string]any{"orderId": uuid.NewString(), "result": "cancelled"})
	publish("evt.order.management.cancelled", map[string]any{"orderId": "not-a-uuid", "result": "cancelled"})
	time.Sleep(2 * time.Second)
	assert.Zero(t, reversed(), "nothing is reversed yet")

	cancelled := map[string]any{"sagaId": uuid.NewString(), "orderId": orderID, "customerId": customer, "result": "cancelled"}
	require.Eventually(t, func() bool {
		publish("evt.order.management.cancelled", cancelled)
		return reversed() == 2
	}, 30*time.Second, 500*time.Millisecond, "the charges were not reversed")
	require.Eventually(t, func() bool { return reversedEvents() == 2 }, 30*time.Second, 50*time.Millisecond)

	publish("evt.order.management.cancelled", cancelled)
	publish("evt.order.management.cancelled", map[string]any{"orderId": orderID, "result": "already_cancelled"})
	time.Sleep(2500 * time.Millisecond) // two relay polls
	assert.Equal(t, 2, reversedEvents(), "one event per charge, however often the cancel is delivered")
	assert.Len(t, charges(), 2, "the charges are kept")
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
			"DB_URL": newDatabase(t, "rating_loss"), "RABBITMQ_URL": url, "HTTP_PORT": testProbePort,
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
		q, err := ch.QueueDeclarePassive("q.rating", true, false, false, false, nil)
		if err != nil {
			return -1
		}
		_ = ch.Close()
		return q.Consumers
	}
	waitConsumers := func() {
		t.Helper()
		require.Eventually(t, func() bool { return consumers() == 1 }, 60*time.Second, 200*time.Millisecond,
			"the rating queue must have a consumer")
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
