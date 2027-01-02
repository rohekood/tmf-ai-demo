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
	"sync/atomic"
	"testing"
	"time"

	"tmf/pkg/health"
	"tmf/pkg/porttest"
	prabbit "tmf/pkg/rabbitmq"
	"tmf/services/pricing/internal/adapter/worker"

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
)

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

// runTests starts the containers and runs the tests. The containers are terminated by defers,
// so one that already started is cleaned up even when the other fails to start.
func runTests(m *testing.M) int {
	if err := os.Chdir("../../"); err != nil {
		log.Printf("Failed to chdir: %v", err)
		return 1
	}

	ctx := context.Background()

	pgContainer, err := postgres.Run(ctx,
		"postgres:15",
		postgres.WithDatabase("pricing_db"),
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

	defaultHealthPort = testProbePort
	listenProbes = kernelAssignedPort(listenProbes)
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

func TestRun_RejectsAnInvalidHealthPortBeforeConnecting(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		switch k {
		case "DB_URL":
			return "postgres://unreachable.invalid/db"
		case "HTTP_PORT":
			return "0"
		}
		return ""
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid HTTP_PORT")
}

func TestRun_FailsWhenTheHealthPortIsTaken(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)

	err = run(context.Background(), func(k string) string {
		if k == "HTTP_PORT" {
			return port
		}
		return testEnv(k)
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to start health server")
}

func TestMainExecution(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(500 * time.Millisecond)
		cancel()
	}()

	err := run(ctx, func(k string) string {
		if k == "DB_URL" {
			return testDBURL
		}
		if k == "RABBITMQ_URL" {
			return testRabbitURL
		}
		return ""
	})

	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
}

func TestRun_RejectsAnInvalidVATRateBeforeConnecting(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		switch k {
		case "DB_URL":
			return "postgres://unreachable.invalid/db"
		case "PRICING_VAT_RATE":
			return "20%"
		}
		return ""
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid PRICING_VAT_RATE")
}

func TestRun_RejectsAnInvalidTaxRateTableBeforeConnecting(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		switch k {
		case "DB_URL":
			return "postgres://unreachable.invalid/db"
		case "PRICING_TAX_RATES":
			return "reduced=ten"
		}
		return ""
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid PRICING_TAX_RATES")
}

func TestRun_RejectsAnInvalidPendingCartTTLBeforeConnecting(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		switch k {
		case "DB_URL":
			return "postgres://unreachable.invalid/db"
		case "PRICING_PENDING_CART_TTL":
			return "soon"
		}
		return ""
	})
	require.Error(t, err)
	assert.EqualError(t, err, `invalid PRICING_PENDING_CART_TTL "soon": want a positive duration such as 720h`)
}

func TestRun_RejectsANonPositivePendingCartTTL(t *testing.T) {
	for _, v := range []string{"0s", "-1h", "30"} {
		err := run(context.Background(), func(k string) string {
			switch k {
			case "DB_URL":
				return "postgres://unreachable.invalid/db"
			case "PRICING_PENDING_CART_TTL":
				return v
			}
			return ""
		})
		assert.EqualError(t, err, `invalid PRICING_PENDING_CART_TTL "`+v+`": want a positive duration such as 720h`)
	}
}

// TestRun_StartsThePendingCartPruner: run starts the pruner with the configured ttl and does not
// return before it has stopped.
func TestRun_StartsThePendingCartPruner(t *testing.T) {
	started := make(chan struct{})
	old := runPruner
	runPruner = func(ctx context.Context, _ *worker.PendingCartPruner) {
		close(started)
		<-ctx.Done()
	}
	defer func() { runPruner = old }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv) }()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("the pending cart pruner was not started")
	}
	cancel()
	require.NoError(t, <-done)
}

func TestRun_NoDBURL(t *testing.T) {
	err := run(context.Background(), func(k string) string { return "" })
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
}

func TestRun_BadDBURL(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		if k == "DB_URL" {
			return "postgres://invalid:invalid@localhost:5432/invalid?sslmode=disable"
		}
		return ""
	})
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
}

func TestRun_BadRabbitURL(t *testing.T) {
	err := run(context.Background(), func(k string) string {
		if k == "DB_URL" {
			return testDBURL
		}
		if k == "RABBITMQ_URL" {
			return "amqp://invalid:invalid@localhost:5672/"
		}
		return ""
	})
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
}

func TestMain_Signal(t *testing.T) {
	_ = os.Setenv("DB_URL", testDBURL)
	_ = os.Setenv("RABBITMQ_URL", testRabbitURL)

	go func() {
		time.Sleep(500 * time.Millisecond)
		p, err := os.FindProcess(os.Getpid())
		if err == nil {
			_ = p.Signal(os.Interrupt)
		}
	}()

	main()
}

func testEnv(k string) string {
	switch k {
	case "DB_URL":
		return testDBURL
	case "RABBITMQ_URL":
		return testRabbitURL
	}
	return ""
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

var dbCounter atomic.Int64

// newDatabase creates an empty, uniquely named database on the test Postgres and returns its
// URL. The name is prefix plus a per-process counter and a random suffix, so repeated runs
// (-count>1) and parallel tests never collide; the database is dropped on cleanup.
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
	return strings.Replace(testDBURL, "/pricing_db?", "/"+name+"?", 1)
}

func TestRun_MigrationSourceMissing(t *testing.T) {
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(t.TempDir()))
	defer func() { require.NoError(t, os.Chdir(wd)) }()

	err = run(context.Background(), testEnv)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to initialize migrations")
}

func TestRun_MigrationUpFails(t *testing.T) {
	url := newDatabase(t, "conflicting")
	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	// A pre-existing table makes the first migration fail with "already exists".
	require.NoError(t, db.Exec("CREATE TABLE price_lookup (id int)").Error)

	err = run(context.Background(), func(k string) string {
		if k == "DB_URL" {
			return url
		}
		return testEnv(k)
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to run migrations")
}

func TestRun_RabbitDialFails(t *testing.T) {
	orig := dialRabbit
	dialRabbit = func(string) (*amqp.Connection, error) { return nil, errors.New("broker down") }
	defer func() { dialRabbit = orig }()

	err := run(context.Background(), testEnv)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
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
	creates := []struct {
		name string
		n    int
		want string
	}{
		{"cart events consumer", 1, "failed to create consumer q.pricing.cart.events"},
		{"catalog consumer", 2, "failed to create consumer q.pricing.catalog.sync"},
		{"customer consumer", 3, "failed to create consumer q.pricing.customer.sync"},
		{"campaign consumer", 4, "failed to create consumer q.pricing.campaign.sync"},
	}
	for _, tc := range creates {
		t.Run(tc.name, func(t *testing.T) {
			n := 0
			orig := newConsumerFunc
			newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
				n++
				if n == tc.n {
					return nil, errors.New("channel refused")
				}
				return fakeConsumer{calls: new(int), failOn: new(int)}, nil
			}
			defer func() { newConsumerFunc = orig }()

			err := run(context.Background(), testEnv)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}

	subs := []struct {
		name string
		n    int
		want string
	}{
		{"cart session updated", 1, "failed to subscribe q.pricing.cart.events to evt.cart.session.updated"},
		{"catalog offerings", 2, "failed to subscribe q.pricing.catalog.sync to evt.catalog.offering.#"},
		{"customer created", 3, "failed to subscribe q.pricing.customer.sync to evt.customer.created"},
		{"customer updated", 4, "failed to subscribe q.pricing.customer.sync to evt.customer.updated"},
		{"campaign created", 5, "failed to subscribe q.pricing.campaign.sync to evt.campaign.created"},
		{"campaign updated", 6, "failed to subscribe q.pricing.campaign.sync to evt.campaign.updated"},
		{"campaign deleted", 7, "failed to subscribe q.pricing.campaign.sync to evt.campaign.deleted"},
	}
	for _, tc := range subs {
		t.Run("subscribe "+tc.name, func(t *testing.T) {
			calls, failOn := 0, tc.n
			orig := newConsumerFunc
			newConsumerFunc = func(*amqp.Connection, string, string, ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
				return fakeConsumer{calls: &calls, failOn: &failOn}, nil
			}
			defer func() { newConsumerFunc = orig }()

			err := run(context.Background(), testEnv)

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestRun_ServesProbes(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, func(k string) string {
			if k == "HTTP_PORT" {
				return testProbePort
			}
			return testEnv(k)
		})
	}()
	port := probePort()

	waitProbe(t, port, "/healthz", http.StatusOK)
	waitProbe(t, port, "/readyz", http.StatusOK)
	cancel()
	require.NoError(t, <-done)
}

// TestRun_PricesACartEndToEnd drives the real wiring: the price replica is fed by a catalog
// event, the tier replica by a customer event, and a cart change makes the service answer with
// cmd.cart.price.update for exactly that cart version, relayed by the outbox worker through
// the broker with the tier discount applied and the correlation id kept. The offering has a
// recurring price and an install fee: the answer carries the fee as a separate oneTime price.
func TestRun_PricesACartEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "pricing_e2e")
	env := func(k string) string {
		switch k {
		case "DB_URL":
			return dbURL
		case "PRICING_VAT_RATE":
			return "0.25"
		case "PRICING_TAX_RATES":
			return "install=0.10"
		}
		return testEnv(k)
	}
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()

	// Listen for the answer before anything is published. The exchange is declared by the
	// service's consumers; declare it here too, the declaration is idempotent.
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.commerce", "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, prabbit.CmdCartPriceUpdate, "ex.domain.commerce", false, nil))
	answers, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, env) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	for _, ex := range []string{"ex.domain.commerce", "catalog_events", "tmf.events"} {
		require.NoError(t, pub.DeclareTopicExchange(ex, true, false, false, false))
	}

	offeringID, customerID, cartID, itemID, campaignID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	// The service binds its queues asynchronously, so replica events are republished until the
	// replica rows show up (an upsert, so repeating is harmless).
	require.Eventually(t, func() bool {
		bg := context.Background()
		_ = pub.Publish(bg, "catalog_events", "evt.catalog.offering.created", map[string]any{"productOffering": map[string]any{
			"id": offeringID, "productOfferingPrice": []map[string]any{
				{"priceType": "recurring", "price": map[string]any{"unit": "EUR", "value": 50}},
				{"priceType": "one_time", "price": map[string]any{"unit": "EUR", "value": 99},
					"tax": []map[string]any{{"taxCategory": "install"}}}}}})
		_ = pub.Publish(bg, "tmf.events", "evt.customer.updated", map[string]any{
			"id": customerID, "characteristics": []map[string]any{{"name": "tier", "value": "VIP"}}})
		_ = pub.Publish(bg, "tmf.events", "evt.campaign.created", map[string]any{
			"id": campaignID, "name": "Winter sale", "discountPercent": 10, "offeringIds": []string{offeringID}})
		var prices, tiers, campaigns int64
		return db.Raw("SELECT count(*) FROM price_lookup WHERE id = ?", offeringID).Scan(&prices).Error == nil && prices == 1 &&
			db.Raw("SELECT count(*) FROM customer_tiers WHERE id = ?", customerID).Scan(&tiers).Error == nil && tiers == 1 &&
			db.Raw("SELECT count(*) FROM campaigns WHERE id = ?", campaignID).Scan(&campaigns).Error == nil && campaigns == 1
	}, 30*time.Second, 500*time.Millisecond, "the replicas were not fed")

	// evt.cart.session.updated carries the whole cart. Republished too: its binding may lag.
	cart := map[string]any{"id": cartID, "customerId": customerID, "version": 3, "status": "Active",
		"items": []map[string]any{{"id": itemID, "offeringId": offeringID, "quantity": 2}}}
	pubCtx := context.WithValue(context.Background(), prabbit.Key(prabbit.HeaderCorrelationID), "corr-pricing")
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	timeout := time.After(30 * time.Second)
	_ = pub.Publish(pubCtx, "ex.domain.commerce", prabbit.EvtCartSessionUpdated, cart)
	for {
		select {
		case <-tick.C:
			_ = pub.Publish(pubCtx, "ex.domain.commerce", prabbit.EvtCartSessionUpdated, cart)
		case d := <-answers:
			var cmd struct {
				CartID     string `json:"cartId"`
				ForVersion int    `json:"forVersion"`
				ItemPrices []struct {
					ItemID    string  `json:"itemId"`
					UnitPrice float64 `json:"unitPrice"`
					Discounts []struct {
						Name   string  `json:"name"`
						Amount float64 `json:"amount"`
					} `json:"discounts"`
					OneTime *struct {
						PriceType string  `json:"priceType"`
						UnitPrice float64 `json:"unitPrice"`
						TaxRate   float64 `json:"taxRate"`
						NetAmount float64 `json:"netAmount"`
						TaxAmount float64 `json:"taxAmount"`
					} `json:"oneTime"`
				} `json:"itemPrices"`
				TotalPrice struct {
					Amount    float64 `json:"amount"`
					NetAmount float64 `json:"netAmount"`
					TaxAmount float64 `json:"taxAmount"`
					TaxRate   float64 `json:"taxRate"`
					Currency  string  `json:"currency"`
					OneTime   *struct {
						PriceType string  `json:"priceType"`
						Amount    float64 `json:"amount"`
						NetAmount float64 `json:"netAmount"`
						TaxAmount float64 `json:"taxAmount"`
						TaxRate   float64 `json:"taxRate"`
					} `json:"oneTime"`
				} `json:"totalPrice"`
			}
			t.Logf("answer on the broker: %s", d.Body)
			require.NoError(t, json.Unmarshal(d.Body, &cmd))
			assert.Equal(t, cartID, cmd.CartID)
			assert.Equal(t, 3, cmd.ForVersion, "the answer names the cart version it priced")
			require.Len(t, cmd.ItemPrices, 1)
			assert.Equal(t, itemID, cmd.ItemPrices[0].ItemID)
			assert.InDelta(t, 35, cmd.ItemPrices[0].UnitPrice, 1e-9, "50 EUR less the 20% VIP discount and the 10% campaign")
			require.Len(t, cmd.ItemPrices[0].Discounts, 2)
			assert.Equal(t, "VIP tier discount", cmd.ItemPrices[0].Discounts[0].Name)
			assert.Equal(t, "Winter sale", cmd.ItemPrices[0].Discounts[1].Name)
			assert.InDelta(t, -5, cmd.ItemPrices[0].Discounts[1].Amount, 1e-9)
			assert.InDelta(t, 70, cmd.TotalPrice.NetAmount, 1e-9)
			assert.InDelta(t, 17.5, cmd.TotalPrice.TaxAmount, 1e-9, "25% VAT on the net 70")
			assert.InDelta(t, 0.25, cmd.TotalPrice.TaxRate, 1e-9)
			assert.InDelta(t, 87.5, cmd.TotalPrice.Amount, 1e-9, "the total is gross")
			assert.Equal(t, "EUR", cmd.TotalPrice.Currency)
			// The install fee is its own price: no tier discount, no campaign, VAT at the
			// fee's own category (10 %), 2 units x 99, and not part of the recurring total.
			require.NotNil(t, cmd.ItemPrices[0].OneTime)
			assert.Equal(t, "oneTime", cmd.ItemPrices[0].OneTime.PriceType)
			assert.InDelta(t, 99, cmd.ItemPrices[0].OneTime.UnitPrice, 1e-9)
			assert.InDelta(t, 0.10, cmd.ItemPrices[0].OneTime.TaxRate, 1e-9)
			assert.InDelta(t, 198, cmd.ItemPrices[0].OneTime.NetAmount, 1e-9)
			assert.InDelta(t, 19.8, cmd.ItemPrices[0].OneTime.TaxAmount, 1e-9)
			require.NotNil(t, cmd.TotalPrice.OneTime)
			assert.Equal(t, "oneTime", cmd.TotalPrice.OneTime.PriceType)
			assert.InDelta(t, 198, cmd.TotalPrice.OneTime.NetAmount, 1e-9)
			assert.InDelta(t, 19.8, cmd.TotalPrice.OneTime.TaxAmount, 1e-9)
			assert.InDelta(t, 0.10, cmd.TotalPrice.OneTime.TaxRate, 1e-9)
			assert.InDelta(t, 217.8, cmd.TotalPrice.OneTime.Amount, 1e-9)
			assert.Equal(t, "corr-pricing", d.Headers[prabbit.HeaderCorrelationID])
			return
		case <-timeout:
			t.Fatal("the service did not answer with cmd.cart.price.update")
		}
	}
}

// TestRun_WaitsForTheOutboxWorker: run does not return before the outbox worker has stopped,
// so a tick cannot hit the closed pool or publisher. The order is on channels: the stub, once
// its context ends, blocks until the test releases it, and the test releases it only after
// seeing run still not returned for a settle period (a run that does not wait returns within a
// small fraction of it). run returning must then follow the release.
func TestRun_WaitsForTheOutboxWorker(t *testing.T) {
	started := make(chan struct{})
	ctxEnded := make(chan struct{})
	release := make(chan struct{})
	stopped := make(chan struct{})
	old := runOutbox
	runOutbox = func(ctx context.Context, _ *worker.OutboxWorker) {
		close(started)
		<-ctx.Done()
		close(ctxEnded)
		<-release // a tick still in flight when the context ends
		close(stopped)
	}
	defer func() { runOutbox = old }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, testEnv) }()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("the outbox worker was not started")
	}
	cancel()
	<-ctxEnded
	select {
	case err := <-done:
		close(release)
		t.Fatalf("run returned (%v) while the outbox worker was still running", err)
	case <-time.After(3 * time.Second):
	}
	close(release)
	require.NoError(t, <-done)
	select {
	case <-stopped:
	default:
		t.Fatal("run returned before the outbox worker stopped")
	}
}

// The production failure: the broker drops the service's connections while it runs. The service
// must keep working afterwards, not just stay up: the consumers are rebuilt on the reconnected
// connection (every queue has a consumer again) and readiness follows the outage. Runs against a
// broker this test owns: close_all_connections drops every client connection on it.
func TestRun_ResumesConsumingAfterBrokerConnectionLoss(t *testing.T) {
	ctx := context.Background()
	rmq, err := rabbitmq.Run(ctx, "rabbitmq:3.12-management-alpine")
	require.NoError(t, err)
	t.Cleanup(func() { _ = rmq.Terminate(ctx) })
	url, err := rmq.AmqpURL(ctx)
	require.NoError(t, err)
	require.NoError(t, awaitBroker(url, brokerReadyTimeout), "rabbitmq container started but the broker is not ready")

	oldDelay := rabbitRetryDelay
	// Long enough that the readiness check can observe the reconnect window.
	rabbitRetryDelay = 750 * time.Millisecond
	t.Cleanup(func() { rabbitRetryDelay = oldDelay })
	probePort := boundProbePort(t)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(runCtx, func(k string) string {
			switch k {
			case "DB_URL":
				return testDBURL
			case "RABBITMQ_URL":
				return url
			case "HTTP_PORT":
				return testProbePort
			}
			return ""
		})
	}()
	port := probePort()

	// consumerCount reports the consumers on a queue, -1 while it does not exist.
	consumerCount := func(conn *amqp.Connection, queue string) int {
		ch, err := conn.Channel()
		require.NoError(t, err)
		q, err := ch.QueueDeclarePassive(queue, true, false, false, false, nil)
		if err != nil {
			return -1 // the failed passive declare closed ch
		}
		_ = ch.Close()
		return q.Consumers
	}
	waitConsumers := func() {
		t.Helper()
		require.Eventually(t, func() bool {
			conn, err := amqp.Dial(url)
			if err != nil {
				return false
			}
			defer func() { _ = conn.Close() }()
			return consumerCount(conn, "q.pricing.cart.events") == 1 && consumerCount(conn, "q.pricing.catalog.sync") == 1 &&
				consumerCount(conn, "q.pricing.customer.sync") == 1 && consumerCount(conn, "q.pricing.campaign.sync") == 1
		}, 60*time.Second, 200*time.Millisecond, "every pricing queue must have a consumer")
	}

	waitConsumers()
	waitProbe(t, port, "/readyz", http.StatusOK)

	code, _, err := rmq.Exec(ctx, []string{"rabbitmqctl", "close_all_connections", "test"})
	require.NoError(t, err)
	require.Equal(t, 0, code)

	// While the supervisor rebuilds the connection the service is not ready but stays alive: a
	// broker outage must not make the orchestrator kill the pod.
	waitProbe(t, port, "/readyz", http.StatusServiceUnavailable)
	assert.Equal(t, http.StatusOK, probeStatus(port, "/healthz"))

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
