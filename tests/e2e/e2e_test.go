package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"tmf/pkg/apiauth/apiauthtest"
	"tmf/pkg/erasure"
	"tmf/pkg/erasure/s3journal"
	"tmf/pkg/rabbitmq"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/suite"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	rabbitmqContainer "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
)

type E2ESuite struct {
	suite.Suite
	ctx          context.Context
	pgContainer  *postgres.PostgresContainer
	rmqContainer *rabbitmqContainer.RabbitMQContainer
	// journalContainer is the S3 API with object lock customer-management appends its erasure journal to.
	journalContainer testcontainers.Container
	journalEndpoint  string
	dbURL            string
	rabbitURL        string
	binaries         map[string]string
	binDir           string
	sourceDirs       map[string]string // NEW: Map service name to source dir
	processes        map[string]*exec.Cmd
	// resourcePort is the HTTP port of resource-allocation, whose pools a test may drain.
	resourcePort string
	// issuer is the token issuer Order Management and Resource Allocation trust (AUTH_ISSUER_URL);
	// the saga path needs no token, but the service refuses to start without it.
	issuer     *apiauthtest.Issuer
	stopIssuer func()
}

func TestE2ESuite(t *testing.T) {
	suite.Run(t, new(E2ESuite))
}

func (s *E2ESuite) SetupSuite() {
	s.ctx = context.Background()
	s.binaries = make(map[string]string)
	// Per-run directory (removed with the test), so concurrent e2e runs on one host never share
	// or delete each other's binaries.
	s.binDir = s.T().TempDir()
	s.sourceDirs = make(map[string]string)
	s.processes = make(map[string]*exec.Cmd)
	s.issuer, s.stopIssuer = apiauthtest.Start()

	// 1. Start RabbitMQ
	var err error
	s.rmqContainer, err = rabbitmqContainer.Run(s.ctx,
		"rabbitmq:3.12-management-alpine",
		rabbitmqContainer.WithAdminPassword("guest"),
	)
	s.Require().NoError(err)
	s.rabbitURL, err = s.rmqContainer.AmqpURL(s.ctx)
	s.Require().NoError(err)
	s.importRabbitDefinitions()

	// 2. Start Postgres
	s.pgContainer, err = postgres.Run(s.ctx,
		"postgres:16", // Switched from alpine to debian to avoid exec format errors in some envs
		postgres.WithDatabase("postgres"),
		postgres.WithUsername("postgres"),
		postgres.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(30*time.Second)),
	)
	s.Require().NoError(err)
	s.dbURL, err = s.pgContainer.ConnectionString(s.ctx, "sslmode=disable")
	s.Require().NoError(err)

	s.startErasureJournal()

	// 3. Setup Databases
	s.setupDatabases()

	// 4. Build Services
	s.buildService("customer-management", "../../services/customer-management/cmd/server", "../../services/customer-management")
	s.buildService("party-management", "../../services/party-management/cmd/server", "../../services/party-management")
	s.buildService("product-catalog-management", "../../services/product-catalog-management/cmd/server", "../../services/product-catalog-management")
	s.buildService("shopping-cart", "../../services/shopping-cart/cmd/server", "../../services/shopping-cart")
	s.buildService("pocv", "../../services/pocv/cmd/server", "../../services/pocv")
	s.buildService("qualification", "../../services/qualification/cmd/server", "../../services/qualification")
	s.buildService("pricing", "../../services/pricing/cmd/server", "../../services/pricing")
	s.buildService("order-management", "../../services/order-management/cmd/server", "../../services/order-management")
	s.buildService("resource-allocation", "../../services/resource-allocation/cmd/server", "")
	s.buildService("product-inventory", "../../services/product-inventory/cmd/server", "../../services/product-inventory")
	s.buildService("service-ordering", "../../services/service-ordering/cmd/server", "../../services/service-ordering")
	s.buildService("recommendation", "../../services/recommendation/cmd/server", "")
	s.buildService("mock-gis", "../../services/qualification/cmd/mock-gis", "")
	s.buildService("mock-billing", "../../services/pocv/cmd/mock-billing", "")

	// 5. Start Services
	// customer-management refuses to start without the services whose erasure confirmation completes a
	// request; the suite erases no customer, so any name will do.
	s.startService("customer-management", "customer", "starting customer management service",
		"ERASURE_EXPECTED_SERVICES=e2e-consumer",
		"ERASURE_JOURNAL_ENDPOINT="+s.journalEndpoint,
		"ERASURE_JOURNAL_BUCKET="+journalBucket,
		"ERASURE_JOURNAL_ACCESS_KEY="+journalAccessKey,
		"ERASURE_JOURNAL_SECRET_KEY="+journalSecretKey,
		"ERASURE_JOURNAL_INSECURE=true")
	s.startService("party-management", "party", "party management service is running")
	s.startService("product-catalog-management", "catalog", "Product Catalog Management Service Started")
	// Resource Allocation answers the checkout saga's capacity hold (cmd.inventory.resource.reserve
	// and .release) and qualification's capacity query from the stand-in network inventory's pools:
	// the migrations seed none, so the fixture stock (8 ports, 8 VLANs, 8 ONTs) is loaded on start.
	s.resourcePort = s.freePort()
	s.startService("resource-allocation", "resourcealloc", "Resource Allocation Service Started", "HTTP_PORT="+s.resourcePort,
		"RESOURCE_STANDIN_SEED_POOLS=true")
	s.startService("mock-gis", "", "Mock GIS Started")
	s.startService("mock-billing", "", "Mock Billing Started")
	s.startService("qualification", "qualification", "Qualification Service Ready")
	// The VAT rate Pricing adds on top of the net total (the compose stack's value): Test20 reads
	// the tax of a priced cart.
	s.startService("pricing", "pricing", "Pricing Service Started", "PRICING_VAT_RATE=0.24")
	s.startService("shopping-cart", "cart", "Shopping Cart Service Started")
	// Wait for "Starting" instead of "Started" to avoid buffering issues/hangs blocking the test
	// The monitor ticks every second so a test can time a saga out without waiting for the 5m
	// SAGA_TIMEOUT: it ages the saga row instead (see ageSaga).
	s.startService("pocv", "pocv", "POCV Service Started", "SAGA_TIMEOUT_INTERVAL=1s")
}

func (s *E2ESuite) TearDownSuite() {
	if s.stopIssuer != nil {
		s.stopIssuer()
	}
	for name, cmd := range s.processes {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			// Reap the killed child; "signal: killed" is the expected result and an
			// already-reaped process just returns an error immediately.
			_ = cmd.Wait()
		}
		fmt.Printf("Stopped %s\n", name)
	}
	if s.pgContainer != nil {
		_ = s.pgContainer.Terminate(s.ctx)
	}
	if s.rmqContainer != nil {
		_ = s.rmqContainer.Terminate(s.ctx)
	}
	if s.journalContainer != nil {
		_ = s.journalContainer.Terminate(s.ctx)
	}
}

// The erasure journal stand-in is the one docker-compose and pkg/erasure/s3journal's tests run:
// SeaweedFS, which implements object lock and the conditional write the journal relies on.
const (
	journalImage     = "chrislusf/seaweedfs:4.59"
	journalBucket    = "tmf-erasure-journal"
	journalAccessKey = "e2e-journal"
	journalSecretKey = "e2e-journal-secret"
)

// startErasureJournal starts the S3 server and creates the object-lock bucket customer-management
// expects (as compose's erasure-journal service does with weed shell).
func (s *E2ESuite) startErasureJournal() {
	c, err := testcontainers.GenericContainer(s.ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        journalImage,
			Cmd:          []string{"mini", "-dir=/data"},
			Env:          map[string]string{"AWS_ACCESS_KEY_ID": journalAccessKey, "AWS_SECRET_ACCESS_KEY": journalSecretKey},
			ExposedPorts: []string{"8333/tcp"},
			WaitingFor:   wait.ForListeningPort("8333/tcp").WithStartupTimeout(2 * time.Minute),
		},
		Started: true,
	})
	if c != nil {
		s.journalContainer = c
	}
	s.Require().NoError(err)
	host, err := c.Host(s.ctx)
	s.Require().NoError(err)
	port, err := c.MappedPort(s.ctx, "8333/tcp")
	s.Require().NoError(err)
	s.journalEndpoint = fmt.Sprintf("%s:%s", host, port.Port())

	create := "echo 's3.bucket.create -name " + journalBucket + " -withLock' | weed shell"
	s.Require().Eventually(func() bool {
		code, out, err := c.Exec(s.ctx, []string{"/bin/sh", "-c", create})
		if err != nil || code != 0 {
			return false
		}
		b, _ := io.ReadAll(out)
		return !strings.Contains(string(b), "error")
	}, 2*time.Minute, 2*time.Second, "create the erasure journal bucket")
}

func (s *E2ESuite) setupDatabases() {
	conn, err := pgx.Connect(s.ctx, s.dbURL)
	s.Require().NoError(err)
	defer func() { _ = conn.Close(s.ctx) }()

	dbs := []string{"cart", "pocv", "party", "customer", "catalog", "qualification", "pricing", "ordermgmt", "resourcealloc", "productinv", "serviceordering"}
	for _, dbName := range dbs {
		_, _ = conn.Exec(s.ctx, fmt.Sprintf("CREATE DATABASE %s;", dbName))
	}
}

// stopService kills a service started with startService and waits for it, so a test can run with
// that service absent (or start it for its own duration only).
func (s *E2ESuite) stopService(name string) {
	cmd := s.processes[name]
	delete(s.processes, name)
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	fmt.Printf("Stopped %s\n", name)
}

func (s *E2ESuite) buildService(name, path, srcDir string) {
	outPath := filepath.Join(s.binDir, name)
	cmd := exec.Command("go", "build", "-o", outPath, path)
	out, err := cmd.CombinedOutput()
	s.Require().NoError(err, "Failed to build %s: %s", name, string(out))
	s.binaries[name] = outPath
	if srcDir != "" {
		abs, _ := filepath.Abs(srcDir)
		s.sourceDirs[name] = abs
	}
}

// freePort returns a TCP port nothing listens on at the moment.
func (s *E2ESuite) freePort() string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	s.Require().NoError(err)
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	s.Require().NoError(err)
	return port
}

func (s *E2ESuite) startService(name, dbName, waitForLog string, extraEnv ...string) {
	binPath := s.binaries[name]
	cmd := exec.Command(binPath)

	// Set working directory if we have one (for migrations)
	if dir, ok := s.sourceDirs[name]; ok {
		cmd.Dir = dir
	}
	cmd.Env = os.Environ()
	cmd.Env = append(cmd.Env, fmt.Sprintf("RABBITMQ_URL=%s", s.rabbitURL))
	// The suite is a test environment: APP_ENV=test lets the services that load erasure keys
	// (shopping-cart, order-management, ...) start on the public development key instead of
	// refusing without ERASURE_REF_KEY. Production defaults are untouched; extraEnv may override.
	cmd.Env = append(cmd.Env, "APP_ENV=test")
	// Every service answers its probes on its own port: they all run on this host, and their
	// defaults (8080, 8081) would collide.
	cmd.Env = append(cmd.Env, fmt.Sprintf("HTTP_PORT=%s", s.freePort()))
	if name == "order-management" || name == "resource-allocation" || name == "product-inventory" || name == "service-ordering" {
		cmd.Env = append(cmd.Env, "AUTH_ISSUER_URL="+s.issuer.URL, "AUTH_AUDIENCE="+apiauthtest.Audience)
	}
	cmd.Env = append(cmd.Env, extraEnv...)

	if dbName != "" {
		host, _ := s.pgContainer.Host(s.ctx)
		port, _ := s.pgContainer.MappedPort(s.ctx, "5432")
		customDSN := fmt.Sprintf("postgres://postgres:postgres@%s:%s/%s?sslmode=disable", host, port.Port(), dbName)
		cmd.Env = append(cmd.Env, fmt.Sprintf("DB_URL=%s", customDSN))
		cmd.Env = append(cmd.Env, fmt.Sprintf("DATABASE_URL=%s", customDSN))
		cmd.Env = append(cmd.Env, fmt.Sprintf("POSTGRES_URL=%s", customDSN))
	}

	// Capture stdout for waiting
	stdout, err := cmd.StdoutPipe()
	s.Require().NoError(err)
	cmd.Stderr = os.Stderr // Pipe stderr directly

	err = cmd.Start()
	s.Require().NoError(err, "Failed to start %s", name)
	s.processes[name] = cmd

	// Wait for log
	ready := make(chan struct{})
	go func() {
		readyClosed := false
		// Simple scanner
		buf := make([]byte, 1024)
		for {
			n, err := stdout.Read(buf)
			if n > 0 {
				chunk := string(buf[:n])
				fmt.Print(chunk) // Echo to test output
				if !readyClosed && contains(chunk, waitForLog) {
					close(ready)
					readyClosed = true
					// CONTINUE READING - don't return!
				}
			}
			if err != nil {
				return
			}
		}
	}()

	select {
	case <-ready:
		fmt.Printf("✅ %s is ready\n", name)
	case <-time.After(60 * time.Second):
		s.FailNow(fmt.Sprintf("Timeout waiting for %s to start", name))
	}
}

func contains(s, substr string) bool {
	// Simple check, import strings if needed, but keeping it minimal
	for i := 0; i < len(s)-len(substr)+1; i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// Helper to publish command
func (s *E2ESuite) publish(ch *amqp.Channel, exchange, routingKey, payload string) {
	err := ch.PublishWithContext(s.ctx, exchange, routingKey, false, false, amqp.Publishing{
		ContentType:   "application/json",
		Body:          []byte(payload),
		CorrelationId: uuid.New().String(),
	})
	s.Require().NoError(err)
}

// publishAsUser publishes a command carrying the originating user's X-User-ID, as the BFF does.
func (s *E2ESuite) publishAsUser(ch *amqp.Channel, exchange, routingKey, payload, userID string) {
	err := ch.PublishWithContext(s.ctx, exchange, routingKey, false, false, amqp.Publishing{
		ContentType:   "application/json",
		Body:          []byte(payload),
		CorrelationId: uuid.New().String(),
		Headers:       amqp.Table{rabbitmq.HeaderUserID: userID},
	})
	s.Require().NoError(err)
}

// Helper to snoop all messages
func (s *E2ESuite) startSnoop(ch *amqp.Channel, exchange string) {
	q, _ := ch.QueueDeclare("", false, true, true, false, nil)
	_ = ch.QueueBind(q.Name, "#", exchange, false, nil)
	msgs, _ := ch.Consume(q.Name, "", true, false, false, false, nil)
	go func() {
		for d := range msgs {
			fmt.Printf("[SNOOP %s] %s: %s\n", exchange, d.RoutingKey, string(d.Body))
		}
	}()
}

// seedCustomer inserts a customer with a specific tier into the customer database
func (s *E2ESuite) seedCustomer(customerID, tier string) {
	host, _ := s.pgContainer.Host(s.ctx)
	port, _ := s.pgContainer.MappedPort(s.ctx, "5432")
	customerDSN := fmt.Sprintf("postgres://postgres:postgres@%s:%s/customer?sslmode=disable", host, port.Port())

	conn, err := pgx.Connect(s.ctx, customerDSN)
	s.Require().NoError(err)
	defer func() { _ = conn.Close(s.ctx) }()

	// Insert customer
	_, err = conn.Exec(s.ctx, `
		INSERT INTO customers (id, name, status, party_id, party_type, created_at, updated_at)
		VALUES ($1, $2, 'active', 'party-123', 'Individual', NOW(), NOW())
		ON CONFLICT (id) DO NOTHING
	`, customerID, fmt.Sprintf("Test Customer %s", tier))
	s.Require().NoError(err)

	// Insert customer characteristic for tier
	charID := uuid.New().String()
	_, err = conn.Exec(s.ctx, `
		INSERT INTO customer_characteristics (id, customer_id, name, value, value_type, created_at, updated_at)
		VALUES ($1, $2, 'tier', $3, 'string', NOW(), NOW())
		ON CONFLICT (id) DO NOTHING
	`, charID, customerID, tier)
	s.Require().NoError(err)

	fmt.Printf("✅ Seeded customer %s with tier %s\n", customerID, tier)
}

// importRabbitDefinitions loads the shared broker topology (scripts/rabbitmq/definitions.json) through
// the management API. Services such as customer-management declare their queues passively and exit
// when the topology is missing, exactly as in the compose stack where the same file is mounted.
func (s *E2ESuite) importRabbitDefinitions() {
	defs, err := os.ReadFile("../../scripts/rabbitmq/definitions.json")
	s.Require().NoError(err)

	endpoint, err := s.rmqContainer.PortEndpoint(s.ctx, "15672/tcp", "http")
	s.Require().NoError(err)

	req, err := http.NewRequestWithContext(s.ctx, http.MethodPost, endpoint+"/api/definitions", bytes.NewReader(defs))
	s.Require().NoError(err)
	req.SetBasicAuth("guest", "guest")
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	s.Require().NoError(err)
	defer func() { _ = resp.Body.Close() }()
	s.Require().Less(resp.StatusCode, 300, "importing RabbitMQ definitions")
}

// seedProductOffering inserts a product offering with a specific price into the catalog database
func (s *E2ESuite) seedProductOffering(offeringID string, basePrice float64) {
	host, _ := s.pgContainer.Host(s.ctx)
	port, _ := s.pgContainer.MappedPort(s.ctx, "5432")
	catalogDSN := fmt.Sprintf("postgres://postgres:postgres@%s:%s/catalog?sslmode=disable", host, port.Port())

	conn, err := pgx.Connect(s.ctx, catalogDSN)
	s.Require().NoError(err)
	defer func() { _ = conn.Close(s.ctx) }()

	// Create price JSONB
	priceJSON := fmt.Sprintf(`[{"id": "%s", "name": "Monthly Fee", "description": "Standard monthly subscription", "priceType": "recurring", "price": {"value": %.2f, "unit": "EUR"}}]`, uuid.New().String(), basePrice)

	// Qualification resolves a category name to its id, and offerings reference the id:
	// seed an Internet and a Fiber category (the default) and list both ids on the offering.
	// The ids are fixed and the insert idempotent: the resolver caches name to id, and tests
	// seed repeatedly into one catalog.
	internetID, fiberID := "e2e-category-internet", "e2e-category-fiber"
	for id, name := range map[string]string{internetID: "Internet", fiberID: "Fiber"} {
		_, err = conn.Exec(s.ctx, `
			INSERT INTO categories (id, name, is_root, lifecycle_status, last_update)
			VALUES ($1, $2, true, 'Active', now())
			ON CONFLICT (id) DO NOTHING
		`, id, name)
		s.Require().NoError(err)
	}
	categoryIDs := fmt.Sprintf(`["%s", "%s"]`, internetID, fiberID)

	// Insert product offering with price in JSONB column
	_, err = conn.Exec(s.ctx, `
		INSERT INTO product_offerings (id, name, description, lifecycle_status, is_bundle, is_sellable, product_offering_price, category_ids)
		VALUES ($1, $2, $3, 'Active', false, true, $4::jsonb, $5::jsonb)
		ON CONFLICT (id) DO NOTHING
	`, offeringID, "Fiber Internet 1000", "High-speed fiber internet", priceJSON, categoryIDs)
	s.Require().NoError(err)

	fmt.Printf("✅ Seeded product offering %s with base price %.2f EUR\n", offeringID, basePrice)
}

// ---------------- TESTS ----------------

func (s *E2ESuite) Test1_HappyPath_FiberOrder() {
	// The real Order Management serves the saga's order step for this test only: Test8 starts it
	// itself, late (it needs an order that arrives after the saga timed out), and must not race
	// a running consumer.
	s.startService("order-management", "ordermgmt", "Order Management Service Started")
	defer s.stopService("order-management")

	conn, _ := amqp.Dial(s.rabbitURL)
	defer func() { _ = conn.Close() }()
	ch, _ := conn.Channel()
	defer func() { _ = ch.Close() }()

	// PRE-DECLARE EXCHANGES to avoid 404 if services are slow
	_ = ch.ExchangeDeclare("ex.domain.market", "topic", true, false, false, false, nil)
	_ = ch.ExchangeDeclare("ex.domain.commerce", "topic", true, false, false, false, nil)
	_ = ch.ExchangeDeclare("ex.domain.order", "topic", true, false, false, false, nil)

	// Start Snoops
	s.startSnoop(ch, "ex.domain.market")
	s.startSnoop(ch, "ex.domain.commerce")
	s.startSnoop(ch, "ex.domain.order")

	// The catalog must hold an orderable Internet offer, or qualification is Unqualified.
	offeringID := uuid.New().String() // Use UUID for Postgres compatibility
	s.seedProductOffering(offeringID, 100.0)

	// The cart prices items from the price rows it syncs from catalog events (the SQL seed emits
	// none). Without a price the cart total is 0 and mock billing declines the payment
	// (InvalidAmount), so announce the offering as the catalog service would.
	_ = ch.ExchangeDeclare("catalog_events", "topic", true, false, false, false, nil)
	s.publish(ch, "catalog_events", "evt.catalog.offering.created",
		fmt.Sprintf(`{"productOffering": {"id": "%s", "name": "Fiber Internet 1000", "lifecycleStatus": "Active", "productOfferingPrice": [{"id": "p1", "priceType": "recurring", "price": {"unit": "EUR", "value": 100}}]}}`, offeringID))
	s.awaitCartPrice(offeringID) // the cart syncs the price asynchronously

	// 1. Qualify
	qQual, _ := ch.QueueDeclare("", false, true, true, false, nil)
	_ = ch.QueueBind(qQual.Name, "evt.qual.checked", "ex.domain.market", false, nil)
	msgsQual, _ := ch.Consume(qQual.Name, "", true, false, false, false, nil)

	// The command carries the originating user; the outbox-relayed evt.qual.checked must too,
	// or the BFF /ws/events hub cannot route it to that user.
	s.publishAsUser(ch, "ex.domain.market", "cmd.qual.eligibility.check",
		`{"address": {"street": "Main St", "city": "Berlin"}, "categoryFilter": ["Internet"]}`, "auth0|e2e-user")

	select {
	case d := <-msgsQual:
		s.Contains(string(d.Body), "Qualified")
		s.Equal("auth0|e2e-user", d.Headers[rabbitmq.HeaderUserID], "evt.qual.checked must carry the originating X-User-ID")
	case <-time.After(60 * time.Second):
		s.Fail("Timeout waiting for qualification")
	}

	// 2. Cart Add
	qCart, _ := ch.QueueDeclare("", false, true, true, false, nil)
	_ = ch.QueueBind(qCart.Name, "evt.cart.session.updated", "ex.domain.commerce", false, nil)
	msgsCart, _ := ch.Consume(qCart.Name, "", true, false, false, false, nil)

	cartID := uuid.New().String()
	s.publish(ch, "ex.domain.commerce", "cmd.cart.item.add",
		fmt.Sprintf(`{"cartId": "%s", "offeringId": "%s", "quantity": 1}`, cartID, offeringID))

	select {
	case <-msgsCart:
		// Cart updated
	case <-time.After(60 * time.Second):
		s.Fail("Timeout waiting for cart")
	}

	// 3. Checkout
	qOrder, _ := ch.QueueDeclare("", false, true, true, false, nil)
	_ = ch.QueueBind(qOrder.Name, "cmd.order.management.create", "ex.domain.order", false, nil)
	msgsOrder, _ := ch.Consume(qOrder.Name, "", true, false, false, false, nil)

	// The saga's status events (what the BFF /ws/events hub forwards to the user).
	qStatus, _ := ch.QueueDeclare("", false, true, true, false, nil)
	_ = ch.QueueBind(qStatus.Name, rabbitmq.EvtOrderSagaStatusChanged, "ex.domain.order", false, nil)
	msgsStatus, _ := ch.Consume(qStatus.Name, "", true, false, false, false, nil)

	// The payment command the saga sends to the payment provider (mock billing here).
	payCmds := s.bindQueue(ch, "ex.domain.order", rabbitmq.CmdPaymentTransactionAuthorize)

	// The BFF submits the checkout on behalf of the authenticated user.
	s.publishAsUser(ch, "ex.domain.order", "cmd.order.checkout.submit", s.checkoutBody(cartID), "auth0|e2e-user")

	// The customer's payment method token travels with the payment command as given: no constant
	// stands in for it.
	var payCmd struct {
		PaymentMethodToken string `json:"paymentMethodToken"`
	}
	s.Require().NoError(json.Unmarshal(s.next(payCmds, "cmd.payment.transaction.authorize").Body, &payCmd))
	s.Equal(e2ePaymentToken, payCmd.PaymentMethodToken, "the payment command must carry the token of the checkout")

	var orderCmd []byte

	// Wait for Final Command (Success)
	// Note: POCV emits cmd.order.management.create.
	// The test needs to listen to this to verify success.
	// We bind qOrder to it.
	select {
	case d := <-msgsOrder:
		// Success!
		s.Contains(string(d.Body), cartID)
		// Reached through two provider replies (inventory, payment), which carry no user:
		// the saga must still stamp the user it stored when it started.
		s.Equal("auth0|e2e-user", d.Headers[rabbitmq.HeaderUserID], "cmd.order.management.create must carry the originating X-User-ID")
		orderCmd = d.Body
	case <-time.After(60 * time.Second):
		s.Fail("Timeout waiting for order creation")
		return
	}

	// 4. The real Order Management consumed the command: the saga ends COMPLETED and reports the
	// order id, and that order exists in Order Management's database for that saga.
	var cmd struct {
		SagaID string `json:"sagaId"`
	}
	s.Require().NoError(json.Unmarshal(orderCmd, &cmd))
	s.Require().NotEmpty(cmd.SagaID, "cmd.order.management.create must carry the sagaId")
	var orderID string
	s.Require().Eventually(func() bool {
		var status string
		status, orderID = s.sagaForCart(cartID)
		return status == "COMPLETED" && orderID != ""
	}, 30*time.Second, 500*time.Millisecond, "saga must end COMPLETED with the order id Order Management reported")
	orderDB := s.dbConn("ordermgmt")
	defer func() { _ = orderDB.Close(s.ctx) }()
	var storedSaga, storedState, storedCart string
	s.Require().NoError(orderDB.QueryRow(s.ctx, "SELECT saga_id::text, state, cart_id FROM product_orders WHERE id = $1", orderID).Scan(&storedSaga, &storedState, &storedCart),
		"an order record must exist for the id the saga reported")
	s.Equal(cmd.SagaID, storedSaga)
	// Order Management completes the order itself when it consumes the saga's COMPLETED status
	// event (services/order-management/docs/ARCHITECTURE.md 1.2): asynchronous to the saga row
	// turning COMPLETED, so wait for the terminal state instead of reading it once.
	// testify's Eventually runs each condition in its own goroutine and returns on timeout
	// without waiting for one still in flight, so the observed state is mutex-guarded.
	var mu sync.Mutex
	var lastState string
	var lastErr error
	if !s.Eventually(func() bool {
		var state string
		err := orderDB.QueryRow(s.ctx, "SELECT state FROM product_orders WHERE id = $1", orderID).Scan(&state)
		mu.Lock()
		defer mu.Unlock()
		lastState, lastErr = state, err
		return err == nil && state == "completed"
	}, 30*time.Second, 250*time.Millisecond, "Order Management must complete the order once the saga is COMPLETED") {
		mu.Lock()
		defer mu.Unlock()
		s.FailNow(fmt.Sprintf("Order Management must complete the order once the saga is COMPLETED: last state=%q, last err=%v", lastState, lastErr))
	}
	s.Equal(cartID, storedCart)

	// 5. Every status transition was published with the user and the saga id; the last one
	// (triggered by the reply above, which carried no user) reports COMPLETED and the order.
	seen := map[string]bool{}
	deadline := time.After(30 * time.Second)
	for !seen["COMPLETED"] {
		select {
		case d, ok := <-msgsStatus:
			if !ok {
				s.FailNow("delivery channel closed while waiting for the COMPLETED saga status event")
			}
			var st struct {
				SagaID  string `json:"sagaId"`
				Status  string `json:"status"`
				OrderID string `json:"orderId"`
			}
			s.Require().NoError(json.Unmarshal(d.Body, &st))
			s.Equal(cmd.SagaID, st.SagaID)
			s.Equal("auth0|e2e-user", d.Headers[rabbitmq.HeaderUserID], "saga status event must carry the originating X-User-ID")
			seen[st.Status] = true
			if st.Status == "COMPLETED" {
				s.Equal(orderID, st.OrderID)
			}
		case <-deadline:
			s.Fail("Timeout waiting for the COMPLETED saga status event", "seen %v", seen)
			return
		}
	}
	s.True(seen["IN_PROGRESS"], "the saga's start must be published too")
}

// awaitCartPrice waits, bounded, until the cart service has synced the offering's price row (it
// does so from evt.catalog.offering.created). A cart item added before that has no price to use
// and the add is retried or dead-lettered, so a test that adds right after announcing an offering
// waits for the row instead of sleeping a guessed time.
func (s *E2ESuite) awaitCartPrice(offeringID string) {
	conn := s.dbConn("cart")
	defer func() { _ = conn.Close(s.ctx) }()
	s.Require().Eventually(func() bool {
		var n int
		err := conn.QueryRow(s.ctx, "SELECT count(*) FROM product_prices WHERE id = $1", offeringID).Scan(&n)
		return err == nil && n == 1
	}, 30*time.Second, 100*time.Millisecond, "the cart never synced a price row for offering %s", offeringID)
}

// sagaForCart returns the status and order id of the newest saga of a cart in the pocv database
// ("" for each if there is none; the order id is "" until the saga completed).
func (s *E2ESuite) sagaForCart(cartID string) (status, orderID string) {
	u, err := url.Parse(s.dbURL)
	s.Require().NoError(err)
	u.Path = "/pocv"
	conn, err := pgx.Connect(s.ctx, u.String())
	s.Require().NoError(err)
	defer func() { _ = conn.Close(s.ctx) }()
	var order *string
	if err := conn.QueryRow(s.ctx, "SELECT status, order_id::text FROM saga_instances WHERE cart_id = $1 ORDER BY created_at DESC LIMIT 1", cartID).Scan(&status, &order); err != nil {
		return "", ""
	}
	if order != nil {
		orderID = *order
	}
	return status, orderID
}

func (s *E2ESuite) Test2_UnhappyPath_QualificationFailed() {
	conn, _ := amqp.Dial(s.rabbitURL)
	defer func() { _ = conn.Close() }()
	ch, _ := conn.Channel()
	defer func() { _ = ch.Close() }()

	qQual, _ := ch.QueueDeclare("", false, true, true, false, nil)
	_ = ch.QueueBind(qQual.Name, "evt.qual.checked", "ex.domain.market", false, nil)
	msgsQual, _ := ch.Consume(qQual.Name, "", true, false, false, false, nil)

	// The catalog must hold an Internet offer, or there is nothing to report as NOT_AVAILABLE.
	s.seedProductOffering(uuid.New().String(), 100.0)

	// City = "Nowhere" triggers mock failure
	s.publish(ch, "ex.domain.market", "cmd.qual.eligibility.check",
		`{"address": {"street": "Main St", "city": "Nowhere"}, "categoryFilter": ["Internet"]}`)

	select {
	case d := <-msgsQual:
		s.Contains(string(d.Body), "Unqualified")

		// Every catalog offer is still returned, NOT_AVAILABLE with the reason as a constraint.
		var result struct {
			Status          string `json:"status"`
			QualifiedOffers []struct {
				Eligibility string   `json:"eligibility"`
				Constraints []string `json:"constraints"`
			} `json:"qualifiedOffers"`
		}
		s.Require().NoError(json.Unmarshal(d.Body, &result))
		s.Equal("Unqualified", result.Status)
		s.Require().NotEmpty(result.QualifiedOffers, "unqualified result must still list the catalog offers")
		for _, o := range result.QualifiedOffers {
			s.Equal("NOT_AVAILABLE", o.Eligibility)
			s.Contains(o.Constraints, "Address outside service area")
		}
	case <-time.After(60 * time.Second):
		s.Fail("Timeout waiting for qualification failure")
	}
}

// e2ePaymentToken is the provider token the checkouts of this suite carry (the shape the mock hosted
// capture issues, validated by tmf/pkg/paymenttoken).
const e2ePaymentToken = "tok_mock_visa_4242_e2e"

// checkoutBody is the cmd.order.checkout.submit the BFF sends for cartID, with the customer's
// payment method token.
func (s *E2ESuite) checkoutBody(cartID string) string {
	return fmt.Sprintf(`{"cartId": "%s", "paymentMethodToken": "%s"}`, cartID, e2ePaymentToken)
}

func (s *E2ESuite) Test3_UnhappyPath_PaymentDeclined() {
	conn, _ := amqp.Dial(s.rabbitURL)
	defer func() { _ = conn.Close() }()
	ch, _ := conn.Channel()
	defer func() { _ = ch.Close() }()

	// 1. Cart with Expensive Item
	cartID := uuid.New().String()

	// Seed Catalog (shopping-cart consumes offering events from the catalog_events exchange)
	_ = ch.ExchangeDeclare("catalog_events", "topic", true, false, false, false, nil)
	offeringID := uuid.New().String()
	// Real ProductOffering event shape, as published by product-catalog-management
	s.publish(ch, "catalog_events", "evt.catalog.offering.created",
		fmt.Sprintf(`{"productOffering": {"id": "%s", "name": "Expensive", "lifecycleStatus": "Active", "productOfferingPrice": [{"id": "p1", "priceType": "recurring", "price": {"unit": "EUR", "value": 2000}}]}}`, offeringID))
	time.Sleep(100 * time.Millisecond)

	s.publish(ch, "ex.domain.commerce", "cmd.cart.item.add",
		fmt.Sprintf(`{"cartId": "%s", "offeringId": "%s", "quantity": 10000}`, cartID, offeringID))

	// Wait for cart update to ensure it's processed (optional but safer)
	time.Sleep(1 * time.Second)

	// 2. Monitor Compensation Event
	qComp, _ := ch.QueueDeclare("", false, true, true, false, nil)
	_ = ch.QueueBind(qComp.Name, "cmd.inventory.resource.release", "ex.domain.order", false, nil)
	msgsComp, _ := ch.Consume(qComp.Name, "", true, false, false, false, nil)
	qReleased, _ := ch.QueueDeclare("", false, true, true, false, nil)
	_ = ch.QueueBind(qReleased.Name, "evt.inventory.resource.released", "ex.domain.order", false, nil)
	msgsReleased, _ := ch.Consume(qReleased.Name, "", true, false, false, false, nil)

	// 3. Checkout
	s.publish(ch, "ex.domain.order", "cmd.order.checkout.submit", s.checkoutBody(cartID))

	select {
	case d := <-msgsComp:
		// Success! Compensation triggered
		s.Contains(string(d.Body), "PaymentDeclined")
	case <-time.After(60 * time.Second):
		s.Fail("Timeout waiting for compensation")
	}

	// 4. Inventory confirms the release and the saga ends FAILED (not stuck COMPENSATING)
	select {
	case <-msgsReleased:
	case <-time.After(60 * time.Second):
		s.Fail("Timeout waiting for inventory release confirmation")
	}
	s.Eventually(func() bool {
		return s.sagaStatusForCart(cartID) == "FAILED"
	}, 30*time.Second, 500*time.Millisecond, "saga must end FAILED after the release is confirmed")
}

// sagaStatusForCart returns the status of the newest saga of a cart in the pocv database ("" if none).
func (s *E2ESuite) sagaStatusForCart(cartID string) string {
	u, err := url.Parse(s.dbURL)
	s.Require().NoError(err)
	u.Path = "/pocv"
	conn, err := pgx.Connect(s.ctx, u.String())
	s.Require().NoError(err)
	defer func() { _ = conn.Close(s.ctx) }()
	var status string
	if err := conn.QueryRow(s.ctx, "SELECT status FROM saga_instances WHERE cart_id = $1 ORDER BY created_at DESC LIMIT 1", cartID).Scan(&status); err != nil {
		return ""
	}
	return status
}

// sagaHistoryForCart returns the history (JSON) of the cart's newest saga ("" if none).
func (s *E2ESuite) sagaHistoryForCart(cartID string) string {
	u, err := url.Parse(s.dbURL)
	s.Require().NoError(err)
	u.Path = "/pocv"
	conn, err := pgx.Connect(s.ctx, u.String())
	s.Require().NoError(err)
	defer func() { _ = conn.Close(s.ctx) }()
	var history string
	if err := conn.QueryRow(s.ctx, "SELECT history::text FROM saga_instances WHERE cart_id = $1 ORDER BY created_at DESC LIMIT 1", cartID).Scan(&history); err != nil {
		return ""
	}
	return history
}

// ageSaga makes the cart's newest saga look as if it had waited for a reply for an hour, so the
// timeout monitor (ticking every second in this suite) times it out at its next tick instead of
// after SAGA_TIMEOUT.
func (s *E2ESuite) ageSaga(cartID string) {
	u, err := url.Parse(s.dbURL)
	s.Require().NoError(err)
	u.Path = "/pocv"
	conn, err := pgx.Connect(s.ctx, u.String())
	s.Require().NoError(err)
	defer func() { _ = conn.Close(s.ctx) }()
	tag, err := conn.Exec(s.ctx, "UPDATE saga_instances SET updated_at = now() - interval '1 hour' WHERE cart_id = $1", cartID)
	s.Require().NoError(err)
	s.Require().EqualValues(1, tag.RowsAffected(), "exactly one saga must be aged")
}

// bindQueue returns a deliveries channel for an exclusive queue bound to routingKey on exchange.
func (s *E2ESuite) bindQueue(ch *amqp.Channel, exchange, routingKey string) <-chan amqp.Delivery {
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	s.Require().NoError(err)
	s.Require().NoError(ch.QueueBind(q.Name, routingKey, exchange, false, nil))
	msgs, err := ch.Consume(q.Name, "", true, false, false, false, nil)
	s.Require().NoError(err)
	return msgs
}

// next returns the next delivery of msgs, failing the test after a minute.
func (s *E2ESuite) next(msgs <-chan amqp.Delivery, what string) amqp.Delivery {
	select {
	case d, ok := <-msgs:
		if !ok {
			s.FailNow("delivery channel closed while waiting for " + what)
		}
		return d
	case <-time.After(60 * time.Second):
		s.FailNow("timeout waiting for " + what)
		return amqp.Delivery{}
	}
}

// nextForSaga returns the next delivery of msgs for sagaID, skipping other sagas' messages, and
// fails the test after a minute.
func (s *E2ESuite) nextForSaga(msgs <-chan amqp.Delivery, sagaID, what string) amqp.Delivery {
	deadline := time.After(60 * time.Second)
	for {
		select {
		case d, ok := <-msgs:
			if !ok {
				s.FailNow("delivery channel closed while waiting for " + what)
			}
			var m struct {
				SagaID string `json:"sagaId"`
			}
			if json.Unmarshal(d.Body, &m) == nil && m.SagaID == sagaID {
				return d
			}
		case <-deadline:
			s.FailNow("timeout waiting for " + what)
		}
	}
}

// Test8: a saga times out while Order Management is creating the order and does not answer: the
// timeout itself releases the inventory and voids the payment mock billing authorised (no reply
// exists to trigger it). Then the order and a payment authorisation arrive late; each late
// success is compensated (the order is cancelled, the payment voided again, idempotently:
// already_voided) while the saga stays TIMED_OUT. The real Order Management is slow, not dead: it
// is down while the saga times out (its queue q.order.management, provisioned by the broker
// definitions, holds the create command meanwhile) and starts afterwards, so it creates the order
// late and then handles the cancel the saga queues for it.
// A checkout whose resource pools are exhausted is refused at the INVENTORY step, before any
// payment is asked for: Resource Allocation answers cmd.inventory.resource.reserve with
// evt.inventory.resource.failed and the saga ends FAILED with INVENTORY_UNAVAILABLE. Draining the
// ONT pool is undone at the end so the other tests find the seeded stock.
func (s *E2ESuite) Test3b_UnhappyPath_PoolExhausted_CheckoutRefusedBeforePayment() {
	conn, _ := amqp.Dial(s.rabbitURL)
	defer func() { _ = conn.Close() }()
	ch, _ := conn.Channel()
	defer func() { _ = ch.Close() }()

	items := make([]map[string]any, 8)
	for i := range items {
		items[i] = map[string]any{"id": fmt.Sprint(i + 1), "action": "add",
			"resource": map[string]any{"resourceSpecification": map[string]any{"id": "RS_ONT"}}}
	}
	post := func(path string, body any) map[string]any {
		raw, err := json.Marshal(body)
		s.Require().NoError(err)
		req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+s.resourcePort+"/tmf-api/resourceOrderingManagement/v4/"+path, bytes.NewReader(raw))
		s.Require().NoError(err)
		req.Header.Set("Content-Type", "application/json")
		// The fulfilment identity: the scopes that allocate and cancel.
		req.Header.Set("Authorization", "Bearer "+s.issuer.Token(apiauthtest.Claims{Sub: "e2e-fulfilment", Scopes: []string{"resourceorder:create:any", "resourceorder:cancel:any"}}))
		resp, err := http.DefaultClient.Do(req)
		s.Require().NoError(err)
		defer func() { _ = resp.Body.Close() }()
		s.Require().Equal(http.StatusCreated, resp.StatusCode)
		var out map[string]any
		s.Require().NoError(json.NewDecoder(resp.Body).Decode(&out))
		return out
	}
	drain := post("resourceOrder", map[string]any{"externalId": "e2e-drain-" + uuid.NewString(), "orderItem": items})
	s.Require().Equal("completed", drain["state"], "the ONT pool is drained")
	defer post("cancelResourceOrder", map[string]any{"resourceOrder": map[string]any{"id": drain["id"]}})

	_ = ch.ExchangeDeclare("catalog_events", "topic", true, false, false, false, nil)
	offeringID := uuid.New().String()
	s.publish(ch, "catalog_events", "evt.catalog.offering.created",
		fmt.Sprintf(`{"productOffering": {"id": "%s", "name": "Cheap", "lifecycleStatus": "Active", "productOfferingPrice": [{"id": "p1", "priceType": "recurring", "price": {"unit": "EUR", "value": 10}}]}}`, offeringID))
	time.Sleep(100 * time.Millisecond)
	cartID := uuid.New().String()
	s.publish(ch, "ex.domain.commerce", "cmd.cart.item.add",
		fmt.Sprintf(`{"cartId": "%s", "offeringId": "%s", "quantity": 1}`, cartID, offeringID))
	time.Sleep(1 * time.Second)

	qPay, _ := ch.QueueDeclare("", false, true, true, false, nil)
	_ = ch.QueueBind(qPay.Name, "cmd.payment.#", "ex.domain.order", false, nil)
	msgsPay, _ := ch.Consume(qPay.Name, "", true, false, false, false, nil)
	qFailed, _ := ch.QueueDeclare("", false, true, true, false, nil)
	_ = ch.QueueBind(qFailed.Name, "evt.inventory.resource.failed", "ex.domain.order", false, nil)
	msgsFailed, _ := ch.Consume(qFailed.Name, "", true, false, false, false, nil)

	s.publish(ch, "ex.domain.order", "cmd.order.checkout.submit", s.checkoutBody(cartID))

	select {
	case d := <-msgsFailed:
		s.Contains(string(d.Body), "InsufficientCapacity")
		s.Contains(string(d.Body), "RS_ONT")
	case <-time.After(60 * time.Second):
		s.Fail("Timeout waiting for the refusal of the capacity hold")
	}
	s.Eventually(func() bool {
		return s.sagaStatusForCart(cartID) == "FAILED"
	}, 30*time.Second, 500*time.Millisecond, "the refused saga must end FAILED")
	select {
	case d := <-msgsPay:
		s.Fail("a payment command was sent for a refused checkout", string(d.Body))
	case <-time.After(1 * time.Second):
	}
}

// seedPaidCart puts one 10 EUR offering into a new cart and returns its id.
func (s *E2ESuite) seedPaidCart(ch *amqp.Channel) string {
	_ = ch.ExchangeDeclare("catalog_events", "topic", true, false, false, false, nil)
	offeringID := uuid.New().String()
	s.publish(ch, "catalog_events", "evt.catalog.offering.created",
		fmt.Sprintf(`{"productOffering": {"id": "%s", "name": "Cheap", "lifecycleStatus": "Active", "productOfferingPrice": [{"id": "p1", "priceType": "recurring", "price": {"unit": "EUR", "value": 10}}]}}`, offeringID))
	time.Sleep(100 * time.Millisecond)
	cartID := uuid.New().String()
	s.publish(ch, "ex.domain.commerce", "cmd.cart.item.add",
		fmt.Sprintf(`{"cartId": "%s", "offeringId": "%s", "quantity": 1}`, cartID, offeringID))
	time.Sleep(1 * time.Second)
	return cartID
}

// A checkout that reaches the saga with nothing to pay with is never charged with a stand-in: the
// PAYMENT step fails as not attempted (no payment command is sent), the reserved inventory is
// released and the saga ends FAILED with the reason PaymentMethodMissing.
func (s *E2ESuite) Test3c_UnhappyPath_NoPaymentMethod_PaymentNotAttempted() {
	conn, _ := amqp.Dial(s.rabbitURL)
	defer func() { _ = conn.Close() }()
	ch, _ := conn.Channel()
	defer func() { _ = ch.Close() }()

	cartID := s.seedPaidCart(ch)
	payments := s.bindQueue(ch, "ex.domain.order", "cmd.payment.#")
	releases := s.bindQueue(ch, "ex.domain.order", rabbitmq.CmdInventoryResourceRelease)

	s.publish(ch, "ex.domain.order", "cmd.order.checkout.submit", fmt.Sprintf(`{"cartId": "%s"}`, cartID))

	select {
	case d := <-releases:
		s.Contains(string(d.Body), "PaymentDeclined")
	case <-time.After(60 * time.Second):
		s.Fail("Timeout waiting for the release of the reserved inventory")
	}
	s.Eventually(func() bool { return s.sagaStatusForCart(cartID) == "FAILED" }, 30*time.Second, 500*time.Millisecond, "the saga must end FAILED")
	s.Contains(s.sagaHistoryForCart(cartID), "PaymentMethodMissing")
	s.Contains(s.sagaHistoryForCart(cartID), "PAYMENT_NOT_ATTEMPTED")
	select {
	case d := <-payments:
		s.Fail("a payment command was sent without a payment method", string(d.Body))
	case <-time.After(1 * time.Second):
	}
}

// A token that is present but not a provider token's shape (here a card number) is refused when the
// command arrives: no saga starts and nothing is reserved or charged.
func (s *E2ESuite) Test3d_UnhappyPath_MalformedPaymentMethod_NoSagaStarts() {
	conn, _ := amqp.Dial(s.rabbitURL)
	defer func() { _ = conn.Close() }()
	ch, _ := conn.Channel()
	defer func() { _ = ch.Close() }()

	cartID := s.seedPaidCart(ch)
	payments := s.bindQueue(ch, "ex.domain.order", "cmd.payment.#")

	s.publish(ch, "ex.domain.order", "cmd.order.checkout.submit", fmt.Sprintf(`{"cartId": "%s", "paymentMethodToken": "4111111111111111"}`, cartID))

	s.Never(func() bool { return s.sagaStatusForCart(cartID) != "" }, 4*time.Second, 250*time.Millisecond, "a checkout with a card number as its token must not start a saga")
	select {
	case d := <-payments:
		s.Fail("a payment command was sent for a refused checkout", string(d.Body))
	default:
	}
}

func (s *E2ESuite) Test8_LateSuccessAfterTimeout_IsCompensated() {
	conn, _ := amqp.Dial(s.rabbitURL)
	defer func() { _ = conn.Close() }()
	ch, _ := conn.Channel()
	defer func() { _ = ch.Close() }()
	_ = ch.ExchangeDeclare("ex.domain.order", "topic", true, false, false, false, nil)

	// A cheap cart (mock billing authorises amounts up to 1000).
	_ = ch.ExchangeDeclare("catalog_events", "topic", true, false, false, false, nil)
	cartID, offeringID := uuid.New().String(), uuid.New().String()
	s.publish(ch, "catalog_events", "evt.catalog.offering.created",
		fmt.Sprintf(`{"productOffering": {"id": "%s", "name": "Cheap", "lifecycleStatus": "Active", "productOfferingPrice": [{"id": "p1", "priceType": "recurring", "price": {"unit": "EUR", "value": 50}}]}}`, offeringID))
	time.Sleep(100 * time.Millisecond)
	s.publish(ch, "ex.domain.commerce", "cmd.cart.item.add",
		fmt.Sprintf(`{"cartId": "%s", "offeringId": "%s", "quantity": 1}`, cartID, offeringID))
	time.Sleep(1 * time.Second)

	// Order Management is not running in this test until the saga has timed out. Creates or
	// cancels other tests left in its queue are not purged (that would hide a command a test
	// wrongly left queued): they are processed when the service starts and every wait below
	// ignores messages of other sagas.

	createCmds := s.bindQueue(ch, "ex.domain.order", rabbitmq.CmdOrderManagementCreate)
	releases := s.bindQueue(ch, "ex.domain.order", rabbitmq.CmdInventoryResourceRelease)
	cancels := s.bindQueue(ch, "ex.domain.order", rabbitmq.CmdOrderManagementCancel)
	cancelled := s.bindQueue(ch, "ex.domain.order", rabbitmq.EvtOrderManagementCancelled)
	voids := s.bindQueue(ch, "ex.domain.order", rabbitmq.CmdPaymentVoid)
	voided := s.bindQueue(ch, "ex.domain.order", rabbitmq.EvtPaymentVoided)

	// 1. The saga reaches the order step (inventory reserved, payment authorised by mock billing)
	// and Order Management does not answer in time.
	s.publishAsUser(ch, "ex.domain.order", "cmd.order.checkout.submit", s.checkoutBody(cartID), "auth0|e2e-user")
	var create struct {
		SagaID string `json:"sagaId"`
	}
	s.Require().NoError(json.Unmarshal(s.next(createCmds, "cmd.order.management.create").Body, &create))
	s.Require().NotEmpty(create.SagaID)

	s.ageSaga(cartID)
	s.Eventually(func() bool { return s.sagaStatusForCart(cartID) == "TIMED_OUT" }, 30*time.Second, 250*time.Millisecond, "the aged saga must time out")
	var release struct {
		Reason string `json:"reason"`
	}
	s.Require().NoError(json.Unmarshal(s.nextForSaga(releases, create.SagaID, "the timeout's inventory release").Body, &release))
	s.Equal("SagaTimedOut", release.Reason, "the inventory is released at the timeout; the saga queues no other release")

	// The same timeout voids the payment mock billing authorised: Order Management never
	// answers, so no late reply would ever trigger the void.
	s.assertVoid(voids, voided, create.SagaID, "voided")

	// 2. Order Management comes up and creates the order after all: it consumes the create the
	// queue held, and the saga, TIMED_OUT, asks it to cancel exactly that order.
	s.startService("order-management", "ordermgmt", "Order Management Service Started")
	defer s.stopService("order-management")
	cancelDelivery := s.nextForSaga(cancels, create.SagaID, "cmd.order.management.cancel")
	var cancel struct {
		SagaID  string `json:"sagaId"`
		OrderID string `json:"orderId"`
		Reason  string `json:"reason"`
	}
	s.Require().NoError(json.Unmarshal(cancelDelivery.Body, &cancel))
	s.Equal(create.SagaID, cancel.SagaID)
	s.NotEmpty(cancel.OrderID)
	s.Equal("SagaTimedOut", cancel.Reason)
	s.Equal("auth0|e2e-user", cancelDelivery.Headers[rabbitmq.HeaderUserID], "the compensation carries the saga's user")

	// 3. Order Management cancels it and confirms; the late order ends cancelled.
	var answer struct {
		SagaID  string `json:"sagaId"`
		OrderID string `json:"orderId"`
		Result  string `json:"result"`
	}
	s.Require().NoError(json.Unmarshal(s.nextForSaga(cancelled, create.SagaID, "evt.order.management.cancelled").Body, &answer))
	s.Equal(create.SagaID, answer.SagaID)
	s.Equal(cancel.OrderID, answer.OrderID)
	s.Equal("cancelled", answer.Result)
	orderDB := s.dbConn("ordermgmt")
	defer func() { _ = orderDB.Close(s.ctx) }()
	var storedState string
	s.Require().NoError(orderDB.QueryRow(s.ctx, "SELECT state FROM product_orders WHERE id = $1", cancel.OrderID).Scan(&storedState))
	s.Equal("cancelled", storedState, "the late order must end cancelled")

	// 4. A late payment authorisation is voided again: the authorisation is already void, so
	// (the real) mock billing answers already_voided and changes nothing.
	s.publish(ch, "ex.domain.order", rabbitmq.EvtPaymentTransactionAuthorized, fmt.Sprintf(`{"sagaId": "%s"}`, create.SagaID))
	s.assertVoid(voids, voided, create.SagaID, "already_voided")

	// 5. The saga stayed TIMED_OUT and did not record the late order.
	status, recordedOrder := s.sagaForCart(cartID)
	s.Equal("TIMED_OUT", status)
	s.Empty(recordedOrder, "a timed-out saga never records a late order")
}

// assertVoid expects the next cmd.payment.void for sagaID (reason SagaTimedOut) and mock billing's
// evt.payment.voided answer with the given result.
func (s *E2ESuite) assertVoid(voids, voided <-chan amqp.Delivery, sagaID, wantResult string) {
	var void struct {
		SagaID string `json:"sagaId"`
		Reason string `json:"reason"`
	}
	s.Require().NoError(json.Unmarshal(s.nextForSaga(voids, sagaID, "cmd.payment.void").Body, &void))
	s.Equal(sagaID, void.SagaID)
	s.Equal("SagaTimedOut", void.Reason)
	var answer struct {
		SagaID string `json:"sagaId"`
		Result string `json:"result"`
	}
	s.Require().NoError(json.Unmarshal(s.nextForSaga(voided, sagaID, "evt.payment.voided").Body, &answer))
	s.Equal(sagaID, answer.SagaID)
	s.Equal(wantResult, answer.Result)
}

// pricingUnitPrice has Pricing price a real cart: it replicates the customer's tier and the
// offering's base price into Pricing, adds the item and returns the unit price Pricing answers
// with. Since the customer-tier discounts moved out of qualification, this is where they apply.
func (s *E2ESuite) pricingUnitPrice(ch *amqp.Channel, customerID, tier, offeringID string, base float64) float64 {
	for _, ex := range []string{"ex.domain.commerce", "catalog_events", "tmf.events"} {
		s.Require().NoError(ch.ExchangeDeclare(ex, "topic", true, false, false, false, nil))
	}
	answers := s.pricingAnswers(ch)
	assertNoDeadLetters := s.watchCartCommandDeadLetters(ch)
	defer func() {
		pricing := s.dbConn("pricing")
		defer func() { _ = pricing.Close(s.ctx) }()
		_, _ = pricing.Exec(s.ctx, "DELETE FROM price_lookup WHERE id = $1", offeringID)
		_, _ = pricing.Exec(s.ctx, "DELETE FROM customer_tiers WHERE id = $1", customerID)
	}()
	s.publishCustomerTier(ch, customerID, tier)
	s.publishOffering(ch, offeringID, &base, time.Now().UTC())
	s.awaitPriceRowActive(offeringID, true)
	s.awaitCustomerTier(customerID)
	s.awaitCartPrice(offeringID)
	cartID := uuid.New().String()
	s.addCartItem(ch, cartID, customerID, offeringID, 1)
	var got priceUpdate
	s.Require().NoError(json.Unmarshal(s.nextForCart(answers, cartID, "Pricing's answer to the real cart").Body, &got))
	s.Require().Len(got.ItemPrices, 1)
	assertNoDeadLetters(cartID)
	return got.ItemPrices[0].UnitPrice
}

func (s *E2ESuite) Test4_QualificationSession_VIPDiscount() {
	// Setup: Seed customer with VIP tier and product offering
	customerID := uuid.New().String()
	offeringID := uuid.New().String()
	basePrice := 100.0
	expectedPrice := 80.0 // 20% discount for VIP, applied by Pricing

	s.seedCustomer(customerID, "VIP")
	s.seedProductOffering(offeringID, basePrice)

	conn, _ := amqp.Dial(s.rabbitURL)
	defer func() { _ = conn.Close() }()
	ch, _ := conn.Channel()
	defer func() { _ = ch.Close() }()

	// Declare exchanges
	_ = ch.ExchangeDeclare("ex.domain.market", "topic", true, false, false, false, nil)

	// 1. Qualify with customer ID
	qQual, _ := ch.QueueDeclare("", false, true, true, false, nil)
	_ = ch.QueueBind(qQual.Name, "evt.qual.checked", "ex.domain.market", false, nil)
	msgsQual, _ := ch.Consume(qQual.Name, "", true, false, false, false, nil)

	s.publish(ch, "ex.domain.market", "cmd.qual.eligibility.check",
		fmt.Sprintf(`{"address": {"street": "Main St", "city": "Berlin"}, "categoryFilter": ["Internet"], "customerId": "%s"}`, customerID))

	var sessionID string
	select {
	case d := <-msgsQual:
		s.Contains(string(d.Body), "Qualified")
		// Extract session ID from response
		var response map[string]any
		_ = json.Unmarshal(d.Body, &response)
		if sid, ok := response["sessionId"].(string); ok {
			sessionID = sid
		}
		s.NotEmpty(sessionID, "Session ID should be present in qualification response")
	case <-time.After(60 * time.Second):
		s.Fail("Timeout waiting for qualification")
	}

	// 2. Verify session contains correct price via RPC
	rpcClient, err := rabbitmq.NewRPCClient(s.rabbitURL, rabbitmq.WithExchange("ex.domain.market"))
	s.Require().NoError(err)

	sessionResp, err := rpcClient.Request(s.ctx, "query.qual.session.get", map[string]string{"sessionId": sessionID})
	s.Require().NoError(err)

	var session map[string]any
	_ = json.Unmarshal(sessionResp, &session)

	// Verify price is discounted
	qualifiedOffers := session["qualifiedOffers"].([]any)
	s.NotEmpty(qualifiedOffers, "Should have qualified offers")
	offer := qualifiedOffers[0].(map[string]any)
	price := offer["price"].(map[string]any)
	actualPrice := price["amount"].(float64)
	s.InDelta(basePrice, actualPrice, 0.01, "qualification returns the base price: tier discounts are Pricing's")

	pricingPrice := s.pricingUnitPrice(ch, customerID, "VIP", offeringID, basePrice)
	s.InDelta(expectedPrice, pricingPrice, 0.01, "VIP customer should get 20%% discount from Pricing")

	fmt.Printf("✅ VIP discount verified: base=%.2f, qualification=%.2f, pricing=%.2f\n", basePrice, actualPrice, pricingPrice)
}

func (s *E2ESuite) Test5_QualificationSession_PremiumDiscount() {
	// Setup: Seed customer with Premium tier and product offering
	customerID := uuid.New().String()
	offeringID := uuid.New().String()
	basePrice := 100.0
	expectedPrice := 90.0 // 10% discount for Premium, applied by Pricing

	s.seedCustomer(customerID, "Premium")
	s.seedProductOffering(offeringID, basePrice)

	conn, _ := amqp.Dial(s.rabbitURL)
	defer func() { _ = conn.Close() }()
	ch, _ := conn.Channel()
	defer func() { _ = ch.Close() }()

	// Declare exchanges
	_ = ch.ExchangeDeclare("ex.domain.market", "topic", true, false, false, false, nil)

	// 1. Qualify with customer ID
	qQual, _ := ch.QueueDeclare("", false, true, true, false, nil)
	_ = ch.QueueBind(qQual.Name, "evt.qual.checked", "ex.domain.market", false, nil)
	msgsQual, _ := ch.Consume(qQual.Name, "", true, false, false, false, nil)

	s.publish(ch, "ex.domain.market", "cmd.qual.eligibility.check",
		fmt.Sprintf(`{"address": {"street": "Main St", "city": "Berlin"}, "categoryFilter": ["Internet"], "customerId": "%s"}`, customerID))

	var sessionID string
	select {
	case d := <-msgsQual:
		s.Contains(string(d.Body), "Qualified")
		// Extract session ID from response
		var response map[string]any
		_ = json.Unmarshal(d.Body, &response)
		if sid, ok := response["sessionId"].(string); ok {
			sessionID = sid
		}
		s.NotEmpty(sessionID, "Session ID should be present in qualification response")
	case <-time.After(60 * time.Second):
		s.Fail("Timeout waiting for qualification")
	}

	// 2. Verify session contains correct price via RPC
	rpcClient, err := rabbitmq.NewRPCClient(s.rabbitURL, rabbitmq.WithExchange("ex.domain.market"))
	s.Require().NoError(err)

	sessionResp, err := rpcClient.Request(s.ctx, "query.qual.session.get", map[string]string{"sessionId": sessionID})
	s.Require().NoError(err)

	var session map[string]any
	_ = json.Unmarshal(sessionResp, &session)

	// Verify price is discounted
	qualifiedOffers := session["qualifiedOffers"].([]any)
	s.NotEmpty(qualifiedOffers, "Should have qualified offers")
	offer := qualifiedOffers[0].(map[string]any)
	price := offer["price"].(map[string]any)
	actualPrice := price["amount"].(float64)
	s.InDelta(basePrice, actualPrice, 0.01, "qualification returns the base price: tier discounts are Pricing's")

	pricingPrice := s.pricingUnitPrice(ch, customerID, "Premium", offeringID, basePrice)
	s.InDelta(expectedPrice, pricingPrice, 0.01, "Premium customer should get 10%% discount from Pricing")

	fmt.Printf("✅ Premium discount verified: base=%.2f, qualification=%.2f, pricing=%.2f\n", basePrice, actualPrice, pricingPrice)
}

func (s *E2ESuite) Test6_QualificationSession_StandardPricing() {
	// Setup: Seed customer with Standard tier and product offering
	customerID := uuid.New().String()
	offeringID := uuid.New().String()
	basePrice := 100.0
	expectedPrice := 100.0 // No discount for Standard

	s.seedCustomer(customerID, "Standard")
	s.seedProductOffering(offeringID, basePrice)

	conn, _ := amqp.Dial(s.rabbitURL)
	defer func() { _ = conn.Close() }()
	ch, _ := conn.Channel()
	defer func() { _ = ch.Close() }()

	// Declare exchanges
	_ = ch.ExchangeDeclare("ex.domain.market", "topic", true, false, false, false, nil)

	// 1. Qualify with customer ID
	qQual, _ := ch.QueueDeclare("", false, true, true, false, nil)
	_ = ch.QueueBind(qQual.Name, "evt.qual.checked", "ex.domain.market", false, nil)
	msgsQual, _ := ch.Consume(qQual.Name, "", true, false, false, false, nil)

	s.publish(ch, "ex.domain.market", "cmd.qual.eligibility.check",
		fmt.Sprintf(`{"address": {"street": "Main St", "city": "Berlin"}, "categoryFilter": ["Internet"], "customerId": "%s"}`, customerID))

	var sessionID string
	select {
	case d := <-msgsQual:
		s.Contains(string(d.Body), "Qualified")
		// Extract session ID from response
		var response map[string]any
		_ = json.Unmarshal(d.Body, &response)
		if sid, ok := response["sessionId"].(string); ok {
			sessionID = sid
		}
		s.NotEmpty(sessionID, "Session ID should be present in qualification response")
	case <-time.After(60 * time.Second):
		s.Fail("Timeout waiting for qualification")
	}

	// 2. Verify session contains correct price via RPC
	rpcClient, err := rabbitmq.NewRPCClient(s.rabbitURL, rabbitmq.WithExchange("ex.domain.market"))
	s.Require().NoError(err)

	sessionResp, err := rpcClient.Request(s.ctx, "query.qual.session.get", map[string]string{"sessionId": sessionID})
	s.Require().NoError(err)

	var session map[string]any
	_ = json.Unmarshal(sessionResp, &session)

	// Verify price is discounted
	qualifiedOffers := session["qualifiedOffers"].([]any)
	s.NotEmpty(qualifiedOffers, "Should have qualified offers")
	offer := qualifiedOffers[0].(map[string]any)
	price := offer["price"].(map[string]any)
	actualPrice := price["amount"].(float64)
	s.InDelta(expectedPrice, actualPrice, 0.01, "Standard customer should get no discount")

	fmt.Printf("✅ Standard pricing verified: base=%.2f, price=%.2f\n", basePrice, actualPrice)
}

func (s *E2ESuite) Test7_QualificationSession_PriceConsistency() {
	// This test verifies that prices calculated during qualification match prices used in shopping cart
	customerID := uuid.New().String()
	offeringID := uuid.New().String()
	basePrice := 100.0
	expectedPrice := 80.0 // 20% VIP discount, applied by Pricing

	s.seedCustomer(customerID, "VIP")
	s.seedProductOffering(offeringID, basePrice)

	conn, _ := amqp.Dial(s.rabbitURL)
	defer func() { _ = conn.Close() }()
	ch, _ := conn.Channel()
	defer func() { _ = ch.Close() }()

	// Declare exchanges
	_ = ch.ExchangeDeclare("ex.domain.market", "topic", true, false, false, false, nil)
	_ = ch.ExchangeDeclare("ex.domain.commerce", "topic", true, false, false, false, nil)

	// 1. Qualify with customer ID
	qQual, _ := ch.QueueDeclare("", false, true, true, false, nil)
	_ = ch.QueueBind(qQual.Name, "evt.qual.checked", "ex.domain.market", false, nil)
	msgsQual, _ := ch.Consume(qQual.Name, "", true, false, false, false, nil)

	s.publish(ch, "ex.domain.market", "cmd.qual.eligibility.check",
		fmt.Sprintf(`{"address": {"street": "Main St", "city": "Berlin"}, "categoryFilter": ["Internet"], "customerId": "%s"}`, customerID))

	var sessionID string
	select {
	case d := <-msgsQual:
		s.Contains(string(d.Body), "Qualified")
		var response map[string]any
		_ = json.Unmarshal(d.Body, &response)
		if sid, ok := response["sessionId"].(string); ok {
			sessionID = sid
		}
		s.NotEmpty(sessionID, "Session ID should be present in qualification response")
	case <-time.After(60 * time.Second):
		s.Fail("Timeout waiting for qualification")
	}

	// 2. Get qualification session price
	rpcClient, err := rabbitmq.NewRPCClient(s.rabbitURL, rabbitmq.WithExchange("ex.domain.market"))
	s.Require().NoError(err)

	sessionResp, err := rpcClient.Request(s.ctx, "query.qual.session.get", map[string]string{"sessionId": sessionID})
	s.Require().NoError(err)

	var session map[string]any
	_ = json.Unmarshal(sessionResp, &session)

	qualifiedOffers := session["qualifiedOffers"].([]any)
	s.NotEmpty(qualifiedOffers, "Should have qualified offers")
	offer := qualifiedOffers[0].(map[string]any)
	qualPrice := offer["price"].(map[string]any)
	qualAmount := qualPrice["amount"].(float64)
	s.InDelta(basePrice, qualAmount, 0.01, "Qualification price is the base price")

	// 3. Add to cart with qualification session ID
	qCart, _ := ch.QueueDeclare("", false, true, true, false, nil)
	_ = ch.QueueBind(qCart.Name, "evt.cart.session.updated", "ex.domain.commerce", false, nil)
	msgsCart, _ := ch.Consume(qCart.Name, "", true, false, false, false, nil)

	cartID := uuid.New().String()
	s.publish(ch, "ex.domain.commerce", "cmd.cart.item.add",
		fmt.Sprintf(`{"cartId": "%s", "offeringId": "%s", "quantity": 1, "qualificationSessionId": "%s"}`, cartID, offeringID, sessionID))

	var cartPrice float64
	select {
	case d := <-msgsCart:
		var cartEvent map[string]any
		_ = json.Unmarshal(d.Body, &cartEvent)
		items := cartEvent["items"].([]any)
		s.Require().Len(items, 1, "Cart should have one item")
		item := items[0].(map[string]any)
		price := item["price"].(map[string]any)
		cartPrice = price["amount"].(float64)
	case <-time.After(60 * time.Second):
		s.Fail("Timeout waiting for cart update")
	}

	// 4. Verify prices match
	s.InDelta(qualAmount, cartPrice, 0.01, "Cart price must match qualification session price")

	// 5. The tier discount is applied where the cart is priced: by Pricing.
	pricingPrice := s.pricingUnitPrice(ch, customerID, "VIP", offeringID, basePrice)
	s.InDelta(expectedPrice, pricingPrice, 0.01, "Pricing applies the VIP discount to the cart")
	fmt.Printf("✅ Price consistency verified: qual=%.2f, cart=%.2f, pricing=%.2f\n", qualAmount, cartPrice, pricingPrice)
}

// dbConn opens a connection to one of the databases the suite created.
func (s *E2ESuite) dbConn(dbName string) *pgx.Conn {
	host, err := s.pgContainer.Host(s.ctx)
	s.Require().NoError(err)
	port, err := s.pgContainer.MappedPort(s.ctx, "5432")
	s.Require().NoError(err)
	conn, err := pgx.Connect(s.ctx, fmt.Sprintf("postgres://postgres:postgres@%s:%s/%s?sslmode=disable", host, port.Port(), dbName))
	s.Require().NoError(err)
	return conn
}

// partyStatus returns the status of a party, or "" while it does not exist yet.
func (s *E2ESuite) partyStatus(conn *pgx.Conn, partyID string) string {
	var status string
	err := conn.QueryRow(s.ctx, "SELECT status FROM parties WHERE id = $1", partyID).Scan(&status)
	if err != nil {
		return ""
	}
	return status
}

// awaitPartyErased waits until the party row is gone: finalising a deletion hard-erases the person
// (docs/architecture/PERSONAL_DATA.md 3.2), no row with the status Deleted is left. Only call it for a
// party that was seen to exist (newSagaParty waits for Initialized).
func (s *E2ESuite) awaitPartyErased(conn *pgx.Conn, partyID string) {
	s.Require().Eventually(func() bool {
		var n int
		return conn.QueryRow(s.ctx, "SELECT count(*) FROM parties WHERE id = $1", partyID).Scan(&n) == nil && n == 0
	}, 60*time.Second, 200*time.Millisecond, "party %s must be erased (is %q)", partyID, s.partyStatus(conn, partyID))
}

// awaitPartyStatus waits until the party reaches want.
func (s *E2ESuite) awaitPartyStatus(conn *pgx.Conn, partyID, want string) {
	s.Require().Eventually(func() bool { return s.partyStatus(conn, partyID) == want }, 60*time.Second, 200*time.Millisecond,
		"party %s must reach status %s (is %q)", partyID, want, s.partyStatus(conn, partyID))
}

// sagaParty is an Initialized party plus the plumbing the party deletion tests share.
type sagaParty struct {
	id      string
	ch      *amqp.Channel
	partyDB *pgx.Conn
	// send publishes a party command with the Authorization header the party service requires
	// (checked for presence only; the saga commands that follow carry none, by design, GAP-012).
	send func(routingKey, payload string, replyTo string)
}

// newSagaParty creates a party through cmd.party.create and waits until it is Initialized. The
// cleanup closes the channel, the connection and the database connection.
func (s *E2ESuite) newSagaParty() (*sagaParty, func()) {
	conn, err := amqp.Dial(s.rabbitURL)
	s.Require().NoError(err)
	ch, err := conn.Channel()
	s.Require().NoError(err)
	partyDB := s.dbConn("party")

	p := &sagaParty{id: uuid.New().String(), ch: ch, partyDB: partyDB}
	p.send = func(routingKey, payload, replyTo string) {
		s.Require().NoError(ch.PublishWithContext(s.ctx, "tmf.party", routingKey, false, false, amqp.Publishing{
			ContentType:   "application/json",
			Body:          []byte(payload),
			CorrelationId: uuid.New().String(),
			ReplyTo:       replyTo,
			Headers:       amqp.Table{rabbitmq.HeaderAuthorization: "Bearer e2e", "user": "e2e-user"},
		}))
	}
	p.send("cmd.party.create", fmt.Sprintf(`{"@type":"Individual","id":%q,"givenName":"Saga","familyName":"Subject"}`, p.id), "")
	s.awaitPartyStatus(partyDB, p.id, "Initialized")

	return p, func() {
		_ = partyDB.Close(s.ctx)
		_ = ch.Close()
		_ = conn.Close()
	}
}

// seedActiveCustomer links an active customer to the party in the customer database.
func (s *E2ESuite) seedActiveCustomer(partyID string) { s.seedPartyCustomer(partyID, "active") }

// seedPartyCustomer links a customer with the given status to the party in the customer database.
// It returns the customer's id.
func (s *E2ESuite) seedPartyCustomer(partyID, status string) string {
	custDB := s.dbConn("customer")
	defer func() { _ = custDB.Close(s.ctx) }()
	id := uuid.New().String()
	_, err := custDB.Exec(s.ctx, `
		INSERT INTO customers (id, name, status, party_id, party_type, created_at, updated_at)
		VALUES ($1, 'Saga Customer', $3, $2, 'Individual', NOW(), NOW())`, id, partyID, status)
	s.Require().NoError(err)
	return id
}

// Test9: the party deletion saga across party-management and customer-management, happy branch.
// Hops: cmd.party.delete -> pre-check (query.customer.search with the caller's token) -> party outbox ->
// evt.party.deletion_initiated on tmf.events -> customer-management consumer ->
// cmd.party.finalize_deletion on tmf.party -> party-management.
func (s *E2ESuite) Test9_PartyDeletionSaga_Finalized() {
	p, cleanup := s.newSagaParty()
	defer cleanup()
	// Observe the saga: the event party-management relays and the command customer-management answers.
	initiated := s.bindQueue(p.ch, "tmf.events", "evt.party.deletion_initiated")
	finalizes := s.bindQueue(p.ch, "tmf.party", "cmd.party.finalize_deletion")

	p.send("cmd.party.delete", fmt.Sprintf(`{"id":%q}`, p.id), "")

	d := s.next(initiated, "evt.party.deletion_initiated")
	s.Contains(string(d.Body), p.id)
	s.Nil(d.Headers[rabbitmq.HeaderAuthorization], "an outbox-relayed event never carries a token")
	d = s.next(finalizes, "cmd.party.finalize_deletion")
	s.Contains(string(d.Body), p.id)
	s.Nil(d.Headers[rabbitmq.HeaderAuthorization], "the saga command carries no token either")
	s.awaitPartyErased(p.partyDB, p.id)
}

// Test10: the delete pre-check works end to end. party-management asks customer-management
// (query.customer.search) with the caller's Authorization, finds the active customer and refuses
// the delete with a CONFLICT reply before any saga starts; the party keeps its Initialized status.
func (s *E2ESuite) Test10_PartyDelete_RejectedByPreCheck() {
	p, cleanup := s.newSagaParty()
	defer cleanup()
	s.seedActiveCustomer(p.id)

	replies := s.bindReplyQueue(p.ch)
	p.send("cmd.party.delete", fmt.Sprintf(`{"id":%q}`, p.id), replies.name)

	d := s.next(replies.msgs, "the cmd.party.delete reply")
	var reply map[string]string
	s.Require().NoError(json.Unmarshal(d.Body, &reply), string(d.Body))
	s.Equal("CONFLICT", reply["code"], "the pre-check must find the customer and refuse: %s", d.Body)
	s.Contains(reply["error"], "linked customers")
	// The reply is sent before the saga would start: the party was never touched (still Initialized).
	s.Equal("Initialized", s.partyStatus(p.partyDB, p.id))
}

// Test11: the saga's cancel branch, independent of the pre-check. The customer becomes active only
// after the pre-check passed: the test unbinds customer-management's event queue, deletes the
// party (pre-check sees no customer, the saga starts), seeds the active customer once the
// deletion_initiated event was observed, then redelivers that event to customer-management, which
// finds the active customer and cancels. Ordered by the observed event, no sleeps.
func (s *E2ESuite) Test11_PartyDeletionSaga_CancelledByCustomerActiveAfterPreCheck() {
	p, cleanup := s.newSagaParty()
	defer cleanup()
	initiated := s.bindQueue(p.ch, "tmf.events", "evt.party.deletion_initiated")
	cancels := s.bindQueue(p.ch, "tmf.party", "cmd.party.cancel_deletion")

	const customerEvents, exchange, key = "customer.events", "tmf.events", "evt.party.deletion_initiated"
	s.Require().NoError(p.ch.QueueUnbind(customerEvents, key, exchange, nil))
	rebind := func() error { return p.ch.QueueBind(customerEvents, key, exchange, false, nil) }
	defer func() {
		// Report a failed rebind: a lost binding would silently break later runs on a reused broker.
		if err := rebind(); err != nil {
			s.T().Errorf("rebinding %s to %s failed: %v", customerEvents, key, err)
		}
	}()

	p.send("cmd.party.delete", fmt.Sprintf(`{"id":%q}`, p.id), "")
	event := s.next(initiated, "evt.party.deletion_initiated")
	s.Contains(string(event.Body), p.id)
	s.Equal("DeletionPending", s.partyStatus(p.partyDB, p.id), "the pre-check passed and the saga started")

	s.seedActiveCustomer(p.id)
	s.Require().NoError(rebind())
	s.Require().NoError(p.ch.PublishWithContext(s.ctx, exchange, key, false, false, amqp.Publishing{
		ContentType: "application/json", Body: event.Body, Headers: event.Headers,
	}))

	d := s.next(cancels, "cmd.party.cancel_deletion")
	s.Contains(string(d.Body), p.id)
	s.Nil(d.Headers[rabbitmq.HeaderAuthorization], "the saga command carries no token")
	s.awaitPartyStatus(p.partyDB, p.id, "Active")
}

// Test12: only an active customer blocks the delete. A party whose only customer is Closed passes
// the pre-check (which counts what the saga counts) and the saga finalizes the deletion.
func (s *E2ESuite) Test12_PartyDelete_ClosedCustomerDoesNotBlock() {
	p, cleanup := s.newSagaParty()
	defer cleanup()
	s.seedPartyCustomer(p.id, "Closed")
	finalizes := s.bindQueue(p.ch, "tmf.party", "cmd.party.finalize_deletion")

	p.send("cmd.party.delete", fmt.Sprintf(`{"id":%q}`, p.id), "")

	d := s.next(finalizes, "cmd.party.finalize_deletion")
	s.Contains(string(d.Body), p.id)
	s.awaitPartyErased(p.partyDB, p.id)
}

// Test13: a catalog write issued over the RabbitMQ command path runs under
// TransactionManager.Run, so it persists and the audit trigger attributes every row change to the
// user of the X-User-ID header. A write outside Run fails (ErrNoTransaction) or is audited as the
// database login, and either shows up here: the other tests seed the catalog by SQL.
func (s *E2ESuite) Test13_CatalogWrites_PersistAndAreAuditedAsTheCommandUser() {
	const user = "auth0|e2e-catalog-user"
	conn, err := amqp.Dial(s.rabbitURL)
	s.Require().NoError(err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	s.Require().NoError(err)
	defer func() { _ = ch.Close() }()
	catalogDB := s.dbConn("catalog")
	defer func() { _ = catalogDB.Close(s.ctx) }()
	reply := s.bindReplyQueue(ch)

	// send publishes a catalog command as the user and returns the reply body.
	send := func(routingKey, payload string) []byte {
		s.Require().NoError(ch.PublishWithContext(s.ctx, "catalog_events", routingKey, false, false, amqp.Publishing{
			ContentType:   "application/json",
			Body:          []byte(payload),
			CorrelationId: uuid.New().String(),
			ReplyTo:       reply.name,
			Headers:       amqp.Table{rabbitmq.HeaderUserID: user},
		}))
		return s.next(reply.msgs, routingKey).Body
	}
	// auditedUsers lists the users the audit trigger recorded for one action on a catalog row.
	auditedUsers := func(id, action string) []string {
		rows, err := catalogDB.Query(s.ctx, `
			SELECT user_name FROM audit.logged_actions
			WHERE table_name = 'catalogs' AND action = $1 AND coalesce(new_data->>'id', original_data->>'id') = $2`, action, id)
		s.Require().NoError(err)
		defer rows.Close()
		var users []string
		for rows.Next() {
			var u string
			s.Require().NoError(rows.Scan(&u))
			users = append(users, u)
		}
		s.Require().NoError(rows.Err())
		return users
	}

	// Create
	var created struct {
		ID string `json:"id"`
	}
	body := send("cmd.catalog.catalog.create", `{"name":"E2E audited catalog","description":"created over RabbitMQ"}`)
	s.Require().NoError(json.Unmarshal(body, &created), string(body))
	s.Require().NotEmpty(created.ID, string(body))
	var name string
	s.Require().NoError(catalogDB.QueryRow(s.ctx, "SELECT name FROM catalogs WHERE id = $1", created.ID).Scan(&name))
	s.Equal("E2E audited catalog", name)
	s.Equal([]string{user}, auditedUsers(created.ID, "I"), "the insert must be audited as the command's user")

	// Update
	body = send("cmd.catalog.catalog.update", fmt.Sprintf(`{"id":%q,"name":"E2E renamed catalog"}`, created.ID))
	s.Require().NoError(json.Unmarshal(body, &created), string(body))
	s.Require().NoError(catalogDB.QueryRow(s.ctx, "SELECT name FROM catalogs WHERE id = $1", created.ID).Scan(&name))
	s.Equal("E2E renamed catalog", name)
	s.Equal([]string{user}, auditedUsers(created.ID, "U"), "the update must be audited as the command's user")

	// Delete
	send("cmd.catalog.catalog.delete", fmt.Sprintf(`{"id":%q}`, created.ID))
	var n int
	s.Require().NoError(catalogDB.QueryRow(s.ctx, "SELECT count(*) FROM catalogs WHERE id = $1", created.ID).Scan(&n))
	s.Zero(n, "the catalog must be deleted")
	s.Equal([]string{user}, auditedUsers(created.ID, "D"), "the delete must be audited as the command's user")
}

// Test13b: the category, specification and offering writes take the same WriteTx/Run path as the
// catalog's, so each create must persist and be audited as the user of the command's X-User-ID
// header. Test13 only covers the catalog aggregate, so a bypass in one of these repositories would
// otherwise go unseen end to end.
func (s *E2ESuite) Test13b_CategorySpecificationOfferingCreates_PersistAndAreAuditedAsTheCommandUser() {
	const user = "auth0|e2e-catalog-aggregates-user"
	conn, err := amqp.Dial(s.rabbitURL)
	s.Require().NoError(err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	s.Require().NoError(err)
	defer func() { _ = ch.Close() }()
	catalogDB := s.dbConn("catalog")
	defer func() { _ = catalogDB.Close(s.ctx) }()
	reply := s.bindReplyQueue(ch)

	for _, c := range []struct{ aggregate, table, payload string }{
		{"category", "categories", `{"name":"E2E audited category","isRoot":true}`},
		{"specification", "product_specifications", `{"name":"E2E audited specification","productNumber":"E2E-AUDIT-1"}`},
		{"offering", "product_offerings", `{"name":"E2E audited offering","isSellable":true}`},
	} {
		routingKey := "cmd.catalog." + c.aggregate + ".create"
		s.Require().NoError(ch.PublishWithContext(s.ctx, "catalog_events", routingKey, false, false, amqp.Publishing{
			ContentType:   "application/json",
			Body:          []byte(c.payload),
			CorrelationId: uuid.New().String(),
			ReplyTo:       reply.name,
			Headers:       amqp.Table{rabbitmq.HeaderUserID: user},
		}))
		body := s.next(reply.msgs, routingKey).Body
		var created struct {
			ID string `json:"id"`
		}
		s.Require().NoError(json.Unmarshal(body, &created), string(body))
		s.Require().NotEmpty(created.ID, string(body))

		var name string
		s.Require().NoError(catalogDB.QueryRow(s.ctx, "SELECT name FROM "+c.table+" WHERE id = $1", created.ID).Scan(&name), c.aggregate)
		s.Contains(name, "E2E audited", c.aggregate+" must be persisted")
		s.Equal([]string{user}, s.customerAuditedUsers(catalogDB, c.table, "I", created.ID),
			c.aggregate+": the insert must be audited as the command's user")
	}
}

// customerAuditedUsers lists the users the audit trigger recorded for one action on a row of a
// customer-management table (matched by the row's id).
func (s *E2ESuite) customerAuditedUsers(custDB *pgx.Conn, table, action, id string) []string {
	rows, err := custDB.Query(s.ctx, `
		SELECT user_name FROM audit.logged_actions
		WHERE table_name = $1 AND action = $2 AND coalesce(new_data->>'id', original_data->>'id') = $3`, table, action, id)
	s.Require().NoError(err)
	defer rows.Close()
	var users []string
	for rows.Next() {
		var u string
		s.Require().NoError(rows.Scan(&u))
		users = append(users, u)
	}
	s.Require().NoError(rows.Err())
	return users
}

// distinct returns the sorted unique values of in.
func distinct(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

// customerAuditCases are the two attributions the customer-management handlers give a write: the
// user of the "user" header, or the service's own system user when the message carries none.
var customerAuditCases = []struct{ name, user, wantAudit string }{
	{"with a command user", "auth0|e2e-customer-user", "auth0|e2e-customer-user"},
	{"without a user", "", "system.customer-management"},
}

// customerHeaders is the header set of a customer command or event: the user (when given) and, for
// commands, the Authorization header the command path requires.
func customerHeaders(user string, withAuth bool) amqp.Table {
	h := amqp.Table{}
	if user != "" {
		h[rabbitmq.HeaderUser] = user
	}
	if withAuth {
		h[rabbitmq.HeaderAuthorization] = "Bearer e2e"
	}
	return h
}

// Test14: cmd.customer.interaction.log writes the interaction under TransactionManager.RunInTransaction:
// the row persists and the audit trigger attributes it to the command's user, or to
// system.customer-management when the command carries none.
func (s *E2ESuite) Test14_CustomerInteractionLog_PersistsAndIsAuditedAsTheCommandUser() {
	conn, err := amqp.Dial(s.rabbitURL)
	s.Require().NoError(err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	s.Require().NoError(err)
	defer func() { _ = ch.Close() }()
	custDB := s.dbConn("customer")
	defer func() { _ = custDB.Close(s.ctx) }()
	reply := s.bindReplyQueue(ch)

	for _, tc := range customerAuditCases {
		customerID := s.seedPartyCustomer(uuid.New().String(), "active")
		s.Require().NoError(ch.PublishWithContext(s.ctx, "tmf.customer", "cmd.customer.interaction.log", false, false, amqp.Publishing{
			ContentType:   "application/json",
			Body:          []byte(fmt.Sprintf(`{"customerId":%q,"channel":"phone","type":"call","description":"e2e %s","agentId":"agent-1"}`, customerID, tc.name)),
			CorrelationId: uuid.New().String(),
			ReplyTo:       reply.name,
			Headers:       customerHeaders(tc.user, true),
		}))
		body := s.next(reply.msgs, "the interaction log reply ("+tc.name+")").Body
		var logged struct{ Status, ID string }
		s.Require().NoError(json.Unmarshal(body, &logged), string(body))
		s.Require().Equal("logged", logged.Status, string(body))
		s.Require().NotEmpty(logged.ID)

		var description string
		s.Require().NoError(custDB.QueryRow(s.ctx, "SELECT description FROM customer_interactions WHERE id = $1", logged.ID).Scan(&description), tc.name)
		s.Equal("e2e "+tc.name, description)
		s.Equal([]string{tc.wantAudit}, distinct(s.customerAuditedUsers(custDB, "customer_interactions", "I", logged.ID)),
			"%s: the interaction insert must be audited as %s", tc.name, tc.wantAudit)
	}
}

// publishPartyEvent publishes an evt.party.* event as party-management's outbox relay does: no
// Authorization header, the user header only when there is a user.
func (s *E2ESuite) publishPartyEvent(routingKey, payload, user string) {
	conn, err := amqp.Dial(s.rabbitURL)
	s.Require().NoError(err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	s.Require().NoError(err)
	defer func() { _ = ch.Close() }()
	s.Require().NoError(ch.PublishWithContext(s.ctx, "tmf.events", routingKey, false, false, amqp.Publishing{
		ContentType:   "application/json",
		Body:          []byte(payload),
		CorrelationId: uuid.New().String(),
		Headers:       customerHeaders(user, false),
	}))
}

// Test15: evt.party.updated renames the customer linked to the party, in a transaction of its own
// per customer, so the update is audited as the event's user (or system.customer-management).
func (s *E2ESuite) Test15_PartyUpdatedEvent_PatchesTheLinkedCustomerAndIsAudited() {
	custDB := s.dbConn("customer")
	defer func() { _ = custDB.Close(s.ctx) }()

	for _, tc := range customerAuditCases {
		partyID := uuid.New().String()
		customerID := s.seedPartyCustomer(partyID, "active")
		s.publishPartyEvent("evt.party.updated",
			fmt.Sprintf(`{"id":%q,"@type":"Individual","givenName":"Ada","familyName":"Lovelace"}`, partyID), tc.user)

		s.Require().Eventually(func() bool {
			var name string
			return custDB.QueryRow(s.ctx, "SELECT name FROM customers WHERE id = $1", customerID).Scan(&name) == nil && name == "Ada Lovelace"
		}, 60*time.Second, 200*time.Millisecond, "%s: the customer must take the party's new name", tc.name)
		s.Equal([]string{tc.wantAudit}, distinct(s.customerAuditedUsers(custDB, "customers", "U", customerID)),
			"%s: the rename must be audited as %s", tc.name, tc.wantAudit)
	}
}

// Test16: evt.party.deleted erases the customers of the party through the erasure path
// (PERSONAL_DATA.md 4.2): intent in the completion ledger, a signed entry in the erasure journal,
// the delete, the redaction of the audit copies (the customer's own actor name pseudonymised, 4.8),
// and every write of the erase attributed to system.customer-management whoever sent the event.
func (s *E2ESuite) Test16_PartyDeletedEvent_ErasesTheLinkedCustomerAndIsAudited() {
	custDB := s.dbConn("customer")
	defer func() { _ = custDB.Close(s.ctx) }()
	journal, err := s3journal.New(s3journal.Config{
		Endpoint: s.journalEndpoint, Bucket: journalBucket, AccessKey: journalAccessKey, SecretKey: journalSecretKey, Insecure: true,
	})
	s.Require().NoError(err)
	// customer-management runs under APP_ENV=test, so it uses the public development ref key.
	keys, err := erasure.LoadConsumerKeys(func(k string) string {
		if k == erasure.EnvAppEnv {
			return "test"
		}
		return ""
	})
	s.Require().NoError(err)

	for _, tc := range customerAuditCases {
		partyID := uuid.New().String()
		customerID := s.seedPartyCustomer(partyID, "active")
		ref := keys.CustomerRef(customerID)

		// A self-service write of the customer: its audit row names the customer as the actor.
		tx, err := custDB.Begin(s.ctx)
		s.Require().NoError(err)
		_, err = tx.Exec(s.ctx, "SELECT set_config('app.current_user', $1, true)", customerID)
		s.Require().NoError(err)
		_, err = tx.Exec(s.ctx, "UPDATE customers SET name = 'Self Service Rename' WHERE id = $1", customerID)
		s.Require().NoError(err)
		s.Require().NoError(tx.Commit(s.ctx))
		s.Equal([]string{customerID}, s.customerAuditedUsers(custDB, "customers", "U", customerID),
			"%s: precondition: the customer's own write is audited under its id", tc.name)

		s.publishPartyEvent("evt.party.deleted", fmt.Sprintf(`{"id":%q}`, partyID), tc.user)

		// The customer is deleted, never closed.
		s.Require().Eventually(func() bool {
			var n int
			return custDB.QueryRow(s.ctx, "SELECT count(*) FROM customers WHERE id = $1", customerID).Scan(&n) == nil && n == 0
		}, 60*time.Second, 200*time.Millisecond, "%s: the customer must be erased", tc.name)

		// The completion ledger: one request, deleted (the expected consumer has not confirmed), asked
		// for by the kind of the actor (never the actor's id).
		wantKind := "system"
		if tc.user != "" {
			wantKind = "staff"
		}
		var requestID, state, requestedBy string
		s.Require().NoError(custDB.QueryRow(s.ctx,
			"SELECT request_id, state, requested_by FROM erasure_requests WHERE customer_ref = $1", ref).Scan(&requestID, &state, &requestedBy), tc.name)
		s.Equal("deleted", state, tc.name)
		s.Equal(wantKind, requestedBy, tc.name)

		// The journal holds the signed request entry, and not the customer's id in clear.
		keysUnder, err := journal.List(s.ctx, "requests/"+ref+"/")
		s.Require().NoError(err, tc.name)
		s.Equal([]string{erasure.RequestKey(ref, requestID)}, keysUnder, "%s: one journal entry for the request", tc.name)
		entry, err := journal.Get(s.ctx, keysUnder[0])
		s.Require().NoError(err, tc.name)
		var logged erasure.RequestEntry
		s.Require().NoError(json.Unmarshal(entry, &logged), string(entry))
		s.Equal(requestID, logged.RequestID, tc.name)
		s.Equal(ref, logged.CustomerRef, tc.name)
		s.NotEmpty(logged.Signature, tc.name)
		s.NotContains(string(entry), customerID, "%s: the journal never holds the id in clear", tc.name)

		// The audit trail of the customer is redacted in place: no row names the customer as the
		// actor or in its data, and the redacted rows remain.
		var named, redacted int
		s.Require().NoError(custDB.QueryRow(s.ctx, `
			SELECT count(*) FILTER (WHERE user_name = $1 OR original_data::text LIKE '%'||$1||'%' OR new_data::text LIKE '%'||$1||'%'),
			       count(*) FILTER (WHERE (original_data->>'redacted' = 'true' OR new_data->>'redacted' = 'true') AND table_name = 'customers')
			FROM audit.logged_actions`, customerID).Scan(&named, &redacted))
		s.Zero(named, "%s: no audit row may still name the erased customer", tc.name)
		s.Positive(redacted, "%s: the customer's audit rows are redacted, not deleted", tc.name)
		var tombstoned int
		s.Require().NoError(custDB.QueryRow(s.ctx,
			"SELECT count(*) FROM audit.logged_actions WHERE table_name = 'customers' AND action = 'U' AND user_name LIKE 'erased-%' AND new_data->>'redacted' = 'true' AND new_data->>'id' LIKE 'erased-%'").Scan(&tombstoned))
		s.Positive(tombstoned, "%s: the customer's own write keeps a tombstone actor", tc.name)

		// The erase itself is audited as the service's system user, never the event's user: the
		// ledger's insert and update and the customer's delete, which shares the update's transaction.
		s.Equal([]string{"system.customer-management"}, distinct(s.requestAuditedUsers(custDB, ref)),
			"%s: the erasure ledger writes must be audited as the system user", tc.name)
		var deleteUsers []string
		rows, err := custDB.Query(s.ctx, `
			SELECT d.user_name FROM audit.logged_actions d
			WHERE d.table_name = 'customers' AND d.action = 'D' AND d.transaction_id IN (
				SELECT transaction_id FROM audit.logged_actions
				WHERE table_name = 'erasure_requests' AND action = 'U' AND new_data->>'customer_ref' = $1)`, ref)
		s.Require().NoError(err)
		for rows.Next() {
			var u string
			s.Require().NoError(rows.Scan(&u))
			deleteUsers = append(deleteUsers, u)
		}
		s.Require().NoError(rows.Err())
		s.Equal([]string{"system.customer-management"}, deleteUsers, "%s: the delete must be audited as the system user", tc.name)
	}
}

// requestAuditedUsers lists the users the audit trigger recorded for the erasure ledger rows of one
// customer reference.
func (s *E2ESuite) requestAuditedUsers(custDB *pgx.Conn, ref string) []string {
	rows, err := custDB.Query(s.ctx, `
		SELECT user_name FROM audit.logged_actions
		WHERE table_name = 'erasure_requests' AND new_data->>'customer_ref' = $1`, ref)
	s.Require().NoError(err)
	defer rows.Close()
	var users []string
	for rows.Next() {
		var u string
		s.Require().NoError(rows.Scan(&u))
		users = append(users, u)
	}
	s.Require().NoError(rows.Err())
	return users
}

// replyQueue is an exclusive queue for RPC replies.
type replyQueue struct {
	name string
	msgs <-chan amqp.Delivery
}

// bindReplyQueue declares an exclusive reply queue (default exchange routing by name).
func (s *E2ESuite) bindReplyQueue(ch *amqp.Channel) replyQueue {
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	s.Require().NoError(err)
	msgs, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	s.Require().NoError(err)
	return replyQueue{name: q.Name, msgs: msgs}
}

// Test17: the BFF's DELETE /api/cart/{cartId}/items/{itemId} sends cmd.cart.item.remove as an RPC
// (the same pkg RPC client, direct reply-to) and waits for the cart's reply. The cart used to
// never reply, so the UI waited the full 15s cartRPCTimeout and then failed. The cart must answer
// a successful remove, a redelivered remove (the item is already gone: idempotent success) and a
// remove on an unknown cart (a NOT_FOUND error envelope the BFF maps to 404), and the removal
// must be visible to a query.cart.get issued after the reply (the UI refetches right after).
func (s *E2ESuite) Test17_CartRemoveItem_RepliesToTheBFFRPC() {
	conn, err := amqp.Dial(s.rabbitURL)
	s.Require().NoError(err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	s.Require().NoError(err)
	defer func() { _ = ch.Close() }()
	s.Require().NoError(ch.ExchangeDeclare("ex.domain.commerce", "topic", true, false, false, false, nil))

	offeringID := uuid.New().String()
	s.seedProductOffering(offeringID, 100.0)
	// The cart adds an item at its synced price only: announce the offering as the catalog would.
	s.Require().NoError(ch.ExchangeDeclare("catalog_events", "topic", true, false, false, false, nil))
	s.publish(ch, "catalog_events", "evt.catalog.offering.created",
		fmt.Sprintf(`{"productOffering": {"id": "%s", "name": "Fiber Internet 1000", "lifecycleStatus": "Active", "productOfferingPrice": [{"id": "p1", "priceType": "recurring", "price": {"unit": "EUR", "value": 100}}]}}`, offeringID))
	s.awaitCartPrice(offeringID)

	updated := s.bindQueue(ch, "ex.domain.commerce", "evt.cart.session.updated")
	cartID := uuid.New().String()
	s.publish(ch, "ex.domain.commerce", "cmd.cart.item.add",
		fmt.Sprintf(`{"cartId": %q, "offeringId": %q, "quantity": 1}`, cartID, offeringID))
	var added struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	s.Require().NoError(json.Unmarshal(s.next(updated, "the cart after the add").Body, &added))
	s.Require().Len(added.Items, 1)
	itemID := added.Items[0].ID

	rpc, err := rabbitmq.NewRPCClient(s.rabbitURL, rabbitmq.WithReplyQueue(rabbitmq.DirectReplyToQueue))
	s.Require().NoError(err)
	defer func() { _ = rpc.Close() }()
	call := func(routingKey string, payload map[string]string) ([]byte, error) {
		// The BFF allows 15s (cartRPCTimeout); a healthy cart answers within moments.
		ctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
		defer cancel()
		return rpc.RequestWithHeaders(ctx, "ex.domain.commerce", routingKey, payload, nil)
	}
	remove := map[string]string{"cartId": cartID, "itemId": itemID}

	reply, err := call("cmd.cart.item.remove", remove)
	s.Require().NoError(err, "the cart must reply to cmd.cart.item.remove instead of leaving the BFF to time out")
	s.NotContains(string(reply), `"error"`)

	cart, err := call("query.cart.get", map[string]string{"cartId": cartID})
	s.Require().NoError(err)
	s.JSONEq(`[]`, itemsOf(s, cart), "the item must be gone once the remove reply arrived")

	reply, err = call("cmd.cart.item.remove", remove)
	s.Require().NoError(err, "a redelivered remove (item already gone) must be answered too")
	s.NotContains(string(reply), `"error"`)

	reply, err = call("cmd.cart.item.remove", map[string]string{"cartId": uuid.New().String(), "itemId": itemID})
	s.Require().NoError(err, "a remove on an unknown cart must be answered with an error envelope")
	var env map[string]string
	s.Require().NoError(json.Unmarshal(reply, &env), string(reply))
	s.Equal("NOT_FOUND", env["code"])
	s.NotEmpty(env["error"])
}

// itemsOf returns the JSON of a cart reply's items array.
func itemsOf(s *E2ESuite, cartJSON []byte) string {
	var c struct {
		Items json.RawMessage `json:"items"`
	}
	s.Require().NoError(json.Unmarshal(cartJSON, &c), string(cartJSON))
	return string(c.Items)
}

// ---------------- Pricing service ----------------

// pricingAnswers binds a queue to the cmd.cart.price.update commands Pricing sends to the cart.
func (s *E2ESuite) pricingAnswers(ch *amqp.Channel) <-chan amqp.Delivery {
	return s.bindQueue(ch, "ex.domain.commerce", "cmd.cart.price.update")
}

// priceUpdate is the part of Pricing's cmd.cart.price.update these tests read.
type priceUpdate struct {
	CartID     string `json:"cartId"`
	ForVersion int    `json:"forVersion"`
	ItemPrices []struct {
		ItemID    string  `json:"itemId"`
		UnitPrice float64 `json:"unitPrice"`
	} `json:"itemPrices"`
}

// publishCartUpdated announces a cart of one item, as the cart's evt.cart.session.updated does.
func (s *E2ESuite) publishCartUpdated(ch *amqp.Channel, cartID, customerID, offeringID string, version int) {
	s.publish(ch, "ex.domain.commerce", "evt.cart.session.updated", fmt.Sprintf(
		`{"id": "%s", "customerId": "%s", "version": %d, "items": [{"id": "item-1", "offeringId": "%s", "quantity": 1}]}`,
		cartID, customerID, version, offeringID))
}

// publishCustomerTier announces a customer's tier to Pricing as customer-management does.
func (s *E2ESuite) publishCustomerTier(ch *amqp.Channel, customerID, tier string) {
	s.publish(ch, "tmf.events", "evt.customer.created", fmt.Sprintf(
		`{"id": "%s", "updatedAt": "%s", "characteristics": [{"name": "tier", "value": "%s"}]}`,
		customerID, time.Now().UTC().Format(time.RFC3339Nano), tier))
}

// publishOffering announces an offering update to Pricing; a nil price announces it without one.
func (s *E2ESuite) publishOffering(ch *amqp.Channel, offeringID string, price *float64, lastUpdate time.Time) {
	prices := "[]"
	if price != nil {
		prices = fmt.Sprintf(`[{"id": "p1", "priceType": "recurring", "price": {"unit": "EUR", "value": %v}}]`, *price)
	}
	s.publish(ch, "catalog_events", "evt.catalog.offering.updated", fmt.Sprintf(
		`{"productOffering": {"id": "%s", "lifecycleStatus": "Active", "lastUpdate": "%s", "productOfferingPrice": %s}}`,
		offeringID, lastUpdate.UTC().Format(time.RFC3339Nano), prices))
}

// awaitPriceAnswer publishes the cart (a new version each time, so no answer is a duplicate of an
// older one) until Pricing answers it: the replicas fill asynchronously, and Pricing leaves a
// cart it cannot price yet unanswered. It returns the answer.
func (s *E2ESuite) awaitPriceAnswer(ch *amqp.Channel, answers <-chan amqp.Delivery, cartID, customerID, offeringID string, version *int) priceUpdate {
	deadline := time.After(60 * time.Second)
	for {
		*version++
		s.publishCartUpdated(ch, cartID, customerID, offeringID, *version)
		select {
		case d, ok := <-answers:
			if !ok {
				s.FailNow("delivery channel closed while waiting for Pricing's answer to the cart " + cartID)
			}
			var u priceUpdate
			s.Require().NoError(json.Unmarshal(d.Body, &u))
			if u.CartID == cartID {
				return u
			}
		case <-time.After(500 * time.Millisecond):
		case <-deadline:
			s.FailNow("Pricing never answered the cart " + cartID)
		}
	}
}

// assertNoPriceAnswer publishes one more version of the cart and asserts Pricing sends nothing
// for it (or any later version) within a few seconds. The caller has seen the replica change in
// Pricing's database first, so an answer would be on its way by now.
func (s *E2ESuite) assertNoPriceAnswer(ch *amqp.Channel, answers <-chan amqp.Delivery, cartID, customerID, offeringID string, version *int) {
	*version++
	probe := *version
	s.publishCartUpdated(ch, cartID, customerID, offeringID, probe)
	timeout := time.After(3 * time.Second)
	for {
		select {
		case d, ok := <-answers:
			if !ok {
				s.FailNow("delivery channel closed while asserting Pricing sent no answer for the cart " + cartID)
			}
			var u priceUpdate
			s.Require().NoError(json.Unmarshal(d.Body, &u))
			s.False(u.CartID == cartID && u.ForVersion >= probe, "Pricing answered cart version %d: %s", u.ForVersion, string(d.Body))
		case <-timeout:
			return
		}
	}
}

// awaitPriceRowActive waits until Pricing's price replica holds the offering with the given state.
func (s *E2ESuite) awaitPriceRowActive(offeringID string, want bool) {
	conn := s.dbConn("pricing")
	defer func() { _ = conn.Close(s.ctx) }()
	s.Require().Eventually(func() bool {
		var active bool
		err := conn.QueryRow(s.ctx, "SELECT active FROM price_lookup WHERE id = $1", offeringID).Scan(&active)
		return err == nil && active == want
	}, 30*time.Second, 100*time.Millisecond, "price_lookup row of %s never became active=%v", offeringID, want)
}

// watchCartCommandDeadLetters binds a queue to the dead-letter exchange of q.cart.commands, where
// the cart's rejected commands (cmd.cart.item.add, cmd.cart.price.update, ...) end up. The
// returned function asserts that none of them concerns the cart: it is the per-cart equivalent of
// "the DLQ depth did not grow" and is not fooled by other tests' dead letters.
func (s *E2ESuite) watchCartCommandDeadLetters(ch *amqp.Channel) func(cartID string) {
	dead := s.bindQueue(ch, "q.cart.commands.dlx", "")
	var seen []amqp.Delivery
	return func(cartID string) {
		// Dead-lettering is immediate for a permanent error and follows the bounded retries
		// otherwise: wait a moment for the stragglers.
		settle := time.After(3 * time.Second)
		for {
			select {
			case d, ok := <-dead:
				if !ok {
					s.FailNow("dead-letter delivery channel closed while watching the cart's rejected commands")
				}
				seen = append(seen, d)
			case <-settle:
				for _, d := range seen {
					s.NotContains(string(d.Body), cartID, "the cart command %s of the cart was dead-lettered: %s", d.RoutingKey, string(d.Body))
				}
				return
			}
		}
	}
}

// addCartItem sends cmd.cart.item.add for the customer, as the BFF does.
func (s *E2ESuite) addCartItem(ch *amqp.Channel, cartID, customerID, offeringID string, quantity int) {
	s.publish(ch, "ex.domain.commerce", "cmd.cart.item.add", fmt.Sprintf(
		`{"cartId": %q, "customerId": %q, "offeringId": %q, "quantity": %d}`, cartID, customerID, offeringID, quantity))
}

// awaitCustomerTier waits until Pricing's tier replica holds the customer.
func (s *E2ESuite) awaitCustomerTier(customerID string) {
	conn := s.dbConn("pricing")
	defer func() { _ = conn.Close(s.ctx) }()
	s.Require().Eventually(func() bool {
		var n int
		err := conn.QueryRow(s.ctx, "SELECT count(*) FROM customer_tiers WHERE id = $1", customerID).Scan(&n)
		return err == nil && n == 1
	}, 30*time.Second, 100*time.Millisecond, "Pricing never stored the tier of customer %s", customerID)
}

// nextForCart returns the next delivery of msgs that concerns the cart, skipping the other tests'.
func (s *E2ESuite) nextForCart(msgs <-chan amqp.Delivery, cartID, what string) amqp.Delivery {
	deadline := time.After(60 * time.Second)
	for {
		select {
		case d, ok := <-msgs:
			if !ok {
				s.FailNow("delivery channel closed while waiting for " + what)
			}
			var m struct {
				ID     string `json:"id"`
				CartID string `json:"cartId"`
			}
			s.Require().NoError(json.Unmarshal(d.Body, &m))
			if m.ID == cartID || m.CartID == cartID {
				return d
			}
		case <-deadline:
			s.FailNow("timeout waiting for " + what)
		}
	}
}

// restartCart replaces the suite's cart service by a new process with the extra environment. The
// cart consumes shared durable queues, so a second instance would compete with the first for its
// commands; the suite's other tests run on the inline cart, so the caller restores it with
// restartCart("CART_PRICING_SOURCE=inline").
func (s *E2ESuite) restartCart(extraEnv ...string) {
	if cmd := s.processes["shopping-cart"]; cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	s.startService("shopping-cart", "cart", "Shopping Cart Service Started", extraEnv...)
}

// Test18: an offering removed from the catalog, by evt.catalog.offering.deleted or by an update
// that leaves it without a price, stops pricing carts: Pricing answers a cart holding it with no
// cmd.cart.price.update, and a later priced update brings the price back.
func (s *E2ESuite) Test18_PricingReplicaRemoval_StopsPricingCarts() {
	conn, err := amqp.Dial(s.rabbitURL)
	s.Require().NoError(err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	s.Require().NoError(err)
	defer func() { _ = ch.Close() }()
	for _, ex := range []string{"ex.domain.commerce", "catalog_events", "tmf.events"} {
		s.Require().NoError(ch.ExchangeDeclare(ex, "topic", true, false, false, false, nil))
	}
	answers := s.pricingAnswers(ch)

	customerID, offeringID, cartID := uuid.New().String(), uuid.New().String(), uuid.New().String()
	version := 0
	t0 := time.Now().UTC()
	price := 100.0
	// Leave no replica rows of this test in Pricing's database.
	defer func() {
		pricing := s.dbConn("pricing")
		defer func() { _ = pricing.Close(s.ctx) }()
		_, _ = pricing.Exec(s.ctx, "DELETE FROM price_lookup WHERE id = $1", offeringID)
		_, _ = pricing.Exec(s.ctx, "DELETE FROM customer_tiers WHERE id = $1", customerID)
	}()

	assertNoDeadLetters := s.watchCartCommandDeadLetters(ch)

	// A real cart: Pricing's answers reach a cart that exists, so none is dead-lettered
	// (ErrCartNotFound) and the cart's own add and its price update are applied.
	s.publishCustomerTier(ch, customerID, "Standard")
	s.publishOffering(ch, offeringID, &price, t0)
	s.awaitPriceRowActive(offeringID, true)
	s.awaitCustomerTier(customerID)
	s.awaitCartPrice(offeringID)
	s.addCartItem(ch, cartID, customerID, offeringID, 1)
	var got priceUpdate
	s.Require().NoError(json.Unmarshal(s.nextForCart(answers, cartID, "Pricing's answer to the real cart").Body, &got))
	version = got.ForVersion // the cart's own version of the add; the probes below go on from it
	s.Require().Len(got.ItemPrices, 1)
	s.InDelta(100.0, got.ItemPrices[0].UnitPrice, 0.001, "control: a priced offering prices the cart")

	// The catalog deletes the offering.
	s.publish(ch, "catalog_events", "evt.catalog.offering.deleted", fmt.Sprintf(
		`{"id": "%s", "deletedAt": "%s"}`, offeringID, t0.Add(time.Minute).Format(time.RFC3339Nano)))
	s.awaitPriceRowActive(offeringID, false)
	s.assertNoPriceAnswer(ch, answers, cartID, customerID, offeringID, &version)

	// It is priced again: the answer is back (so the silence above is the removal, not a broken flow).
	s.publishOffering(ch, offeringID, &price, t0.Add(2*time.Minute))
	s.awaitPriceRowActive(offeringID, true)
	s.awaitPriceAnswer(ch, answers, cartID, customerID, offeringID, &version)

	// An update that leaves it without a price removes it as well.
	s.publishOffering(ch, offeringID, nil, t0.Add(3*time.Minute))
	s.awaitPriceRowActive(offeringID, false)
	s.assertNoPriceAnswer(ch, answers, cartID, customerID, offeringID, &version)

	assertNoDeadLetters(cartID)
}

// Test19: the cents rule (the discounted unit price is rounded to cents) end to end: 19.99 for a
// VIP (20% off) is 15.99 in Pricing's answer, not 15.992, and the qualification session carries
// the undiscounted 19.99 (tier discounts are Pricing's alone).
func (s *E2ESuite) Test19_FractionalPrice_VIPDiscountRoundsToCentsInPricing() {
	customerID, offeringID := uuid.New().String(), uuid.New().String()
	s.seedCustomer(customerID, "VIP")
	s.seedProductOffering(offeringID, 19.99)
	// Other tests read the first qualified offer, so the 19.99 offering must not outlive this one.
	defer func() {
		catalog := s.dbConn("catalog")
		defer func() { _ = catalog.Close(s.ctx) }()
		_, _ = catalog.Exec(s.ctx, "DELETE FROM product_offerings WHERE id = $1", offeringID)
	}()

	conn, err := amqp.Dial(s.rabbitURL)
	s.Require().NoError(err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	s.Require().NoError(err)
	defer func() { _ = ch.Close() }()
	for _, ex := range []string{"ex.domain.market", "ex.domain.commerce", "catalog_events", "tmf.events"} {
		s.Require().NoError(ch.ExchangeDeclare(ex, "topic", true, false, false, false, nil))
	}

	// Qualification.
	qualified := s.bindQueue(ch, "ex.domain.market", "evt.qual.checked")
	s.publish(ch, "ex.domain.market", "cmd.qual.eligibility.check",
		fmt.Sprintf(`{"address": {"street": "Main St", "city": "Berlin"}, "categoryFilter": ["Internet"], "customerId": "%s"}`, customerID))
	var checked map[string]any
	s.Require().NoError(json.Unmarshal(s.next(qualified, "qualification").Body, &checked))
	sessionID, _ := checked["sessionId"].(string)
	s.Require().NotEmpty(sessionID)

	rpcClient, err := rabbitmq.NewRPCClient(s.rabbitURL, rabbitmq.WithExchange("ex.domain.market"))
	s.Require().NoError(err)
	sessionResp, err := rpcClient.Request(s.ctx, "query.qual.session.get", map[string]string{"sessionId": sessionID})
	s.Require().NoError(err)
	var session struct {
		QualifiedOffers []struct {
			OfferingID string `json:"offeringId"`
			Price      struct {
				Amount float64 `json:"amount"`
			} `json:"price"`
		} `json:"qualifiedOffers"`
	}
	s.Require().NoError(json.Unmarshal(sessionResp, &session))
	var qualAmount float64
	for _, o := range session.QualifiedOffers {
		if o.OfferingID == offeringID {
			qualAmount = o.Price.Amount
		}
	}
	s.InDelta(19.99, qualAmount, 0.0001, "qualification returns the base price")

	// Pricing, on a real cart: the cart's own evt.cart.session.updated is what Pricing answers.
	answers := s.pricingAnswers(ch)
	assertNoDeadLetters := s.watchCartCommandDeadLetters(ch)
	price := 19.99
	// Leave no replica rows of this test in Pricing's database.
	defer func() {
		pricing := s.dbConn("pricing")
		defer func() { _ = pricing.Close(s.ctx) }()
		_, _ = pricing.Exec(s.ctx, "DELETE FROM price_lookup WHERE id = $1", offeringID)
		_, _ = pricing.Exec(s.ctx, "DELETE FROM customer_tiers WHERE id = $1", customerID)
	}()
	s.publishCustomerTier(ch, customerID, "VIP")
	s.publishOffering(ch, offeringID, &price, time.Now().UTC())
	s.awaitPriceRowActive(offeringID, true)
	s.awaitCustomerTier(customerID)
	s.awaitCartPrice(offeringID)
	cartID := uuid.New().String()
	s.addCartItem(ch, cartID, customerID, offeringID, 1)
	var got priceUpdate
	s.Require().NoError(json.Unmarshal(s.nextForCart(answers, cartID, "Pricing's answer to the real cart").Body, &got))
	s.Require().Len(got.ItemPrices, 1)
	s.InDelta(15.99, got.ItemPrices[0].UnitPrice, 0.0001, "pricing rounds 19.99 at 20%% off to cents")

	assertNoDeadLetters(cartID)
}

// Test20: the cart runs with CART_PRICING_SOURCE=pricing, the mode the cutover switches to. An item
// is added unpriced (price 0, status Pricing, no total), Pricing prices the cart for that version
// and the cart announces evt.cart.session.priced: Active, the item at the VIP price, and the
// gross the customer pays equal to net + tax. The cart reads no price of its own: the offering is
// announced to Pricing alone (the cart's product_prices would not hold it either way).
func (s *E2ESuite) Test20_CartPricedByPricing_ItemAddedUnpricedThenPriced() {
	// Registered first: a restart that fails part-way still restores the inline cart.
	defer s.restartCart("CART_PRICING_SOURCE=inline")
	s.restartCart("CART_PRICING_SOURCE=pricing")

	conn, err := amqp.Dial(s.rabbitURL)
	s.Require().NoError(err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	s.Require().NoError(err)
	defer func() { _ = ch.Close() }()
	for _, ex := range []string{"ex.domain.commerce", "catalog_events", "tmf.events"} {
		s.Require().NoError(ch.ExchangeDeclare(ex, "topic", true, false, false, false, nil))
	}

	customerID, offeringID, cartID := uuid.New().String(), uuid.New().String(), uuid.New().String()
	price := 19.99
	defer func() {
		pricing := s.dbConn("pricing")
		defer func() { _ = pricing.Close(s.ctx) }()
		_, _ = pricing.Exec(s.ctx, "DELETE FROM price_lookup WHERE id = $1", offeringID)
		_, _ = pricing.Exec(s.ctx, "DELETE FROM customer_tiers WHERE id = $1", customerID)
	}()
	s.publishCustomerTier(ch, customerID, "VIP")
	s.publishOffering(ch, offeringID, &price, time.Now().UTC())
	s.awaitPriceRowActive(offeringID, true)
	s.awaitCustomerTier(customerID)

	updated := s.bindQueue(ch, "ex.domain.commerce", "evt.cart.session.updated")
	priced := s.bindQueue(ch, "ex.domain.commerce", "evt.cart.session.priced")
	assertNoDeadLetters := s.watchCartCommandDeadLetters(ch)

	s.addCartItem(ch, cartID, customerID, offeringID, 2)

	type cartView struct {
		ID         string `json:"id"`
		CustomerID string `json:"customerId"`
		Status     string `json:"status"`
		Version    int    `json:"version"`
		Items      []struct {
			UnitAmount float64 `json:"unitAmount"`
			Quantity   int     `json:"quantity"`
		} `json:"items"`
		TotalPriceAmount float64 `json:"totalPriceAmount"`
		TotalNetAmount   float64 `json:"totalNetAmount"`
		TotalTaxAmount   float64 `json:"totalTaxAmount"`
		TaxRate          float64 `json:"taxRate"`
	}

	// Unpriced first: Pricing's answer is what prices it.
	var added cartView
	s.Require().NoError(json.Unmarshal(s.nextForCart(updated, cartID, "the cart after the add").Body, &added))
	s.Equal(customerID, added.CustomerID, "the cart records the customer Pricing prices by")
	s.Equal("Pricing", added.Status)
	s.Require().Len(added.Items, 1)
	s.Equal(0.0, added.Items[0].UnitAmount, "the item is added unpriced")
	s.Equal(0.0, added.TotalPriceAmount)

	// Then priced by Pricing, for that version.
	var done cartView
	s.Require().NoError(json.Unmarshal(s.nextForCart(priced, cartID, "evt.cart.session.priced").Body, &done))
	s.Equal(added.Version, done.Version)
	s.Equal("Active", done.Status)
	s.Require().Len(done.Items, 1)
	s.InDelta(15.99, done.Items[0].UnitAmount, 0.0001, "VIP price of 19.99 at 20%% off, rounded to cents")
	s.InDelta(31.98, done.TotalNetAmount, 0.005, "net is 2 x 15.99")
	s.Greater(done.TotalTaxAmount, 0.0, "Pricing adds tax")
	s.Greater(done.TaxRate, 0.0)
	s.InDelta(done.TotalNetAmount+done.TotalTaxAmount, done.TotalPriceAmount, 0.005, "gross (totalPriceAmount) = net + tax")

	// The cart API serves the same priced cart.
	rpc, err := rabbitmq.NewRPCClient(s.rabbitURL, rabbitmq.WithReplyQueue(rabbitmq.DirectReplyToQueue))
	s.Require().NoError(err)
	defer func() { _ = rpc.Close() }()
	reply, err := rpc.RequestWithHeaders(s.ctx, "ex.domain.commerce", "query.cart.get", map[string]string{"cartId": cartID}, nil)
	s.Require().NoError(err)
	var got cartView
	s.Require().NoError(json.Unmarshal(reply, &got), string(reply))
	s.Equal("Active", got.Status)
	s.InDelta(done.TotalPriceAmount, got.TotalPriceAmount, 0.0001)
	s.InDelta(got.TotalNetAmount+got.TotalTaxAmount, got.TotalPriceAmount, 0.005)

	assertNoDeadLetters(cartID)
}

// Test21: erasing a customer starts the deletion of the person behind it when no other customer is left
// (owner decision 2026-12-31, PERSONAL_DATA.md 4.2 item 3). Hops: cmd.customer.delete -> the erase
// transaction queues cmd.party.initiate_deletion in the outbox -> customer.events -> tmf.party ->
// party-management (no token) -> the saga (evt.party.deletion_initiated, cmd.party.finalize_deletion) ->
// the person is hard-erased. A person with another customer keeps the party after the first erasure.
func (s *E2ESuite) Test21_CustomerErasure_StartsThePartyDeletionOfTheLastCustomerOnly() {
	p, cleanup := s.newSagaParty()
	defer cleanup()
	starts := s.bindQueue(p.ch, "tmf.party", "cmd.party.initiate_deletion")
	first := s.seedPartyCustomer(p.id, "active")
	second := s.seedPartyCustomer(p.id, "active")
	custDB := s.dbConn("customer")
	defer func() { _ = custDB.Close(s.ctx) }()
	erase := func(customerID string) {
		s.Require().NoError(p.ch.PublishWithContext(s.ctx, "tmf.customer", "cmd.customer.delete", false, false, amqp.Publishing{
			ContentType: "application/json", Body: []byte(fmt.Sprintf(`{"id":%q}`, customerID)),
			CorrelationId: uuid.New().String(), Headers: customerHeaders(customerID, true), // self-service
		}))
		s.Require().Eventually(func() bool {
			var n int
			return custDB.QueryRow(s.ctx, "SELECT count(*) FROM customers WHERE id = $1", customerID).Scan(&n) == nil && n == 0
		}, 60*time.Second, 200*time.Millisecond, "customer %s must be erased", customerID)
	}

	queued := func() (n int) { // the command is written in the erase transaction: no waiting needed
		s.Require().NoError(custDB.QueryRow(s.ctx,
			"SELECT count(*) FROM outbox_events WHERE routing_key = 'cmd.party.initiate_deletion' AND payload->>'id' = $1", p.id).Scan(&n))
		return n
	}

	erase(first)
	s.Zero(queued(), "the person has another customer: no party deletion is queued")
	s.Equal("Initialized", s.partyStatus(p.partyDB, p.id), "the party stays")

	erase(second)
	s.Equal(1, queued(), "the last customer queues exactly one party deletion")
	d := s.next(starts, "cmd.party.initiate_deletion")
	s.Contains(string(d.Body), p.id)
	s.Nil(d.Headers[rabbitmq.HeaderAuthorization], "the command carries no token")
	s.awaitPartyErased(p.partyDB, p.id)
	select {
	case extra := <-starts:
		s.Failf("a second party deletion was started", "%s", extra.Body)
	default:
	}
}

// Test22: the recommendation service reads what a customer holds from Product Inventory with its
// own service token (OAuth2 client credentials, scope product:read:any), so the recommendation
// depends on that read. Seeded: two priced Internet offerings and, in Product Inventory's database,
// one product of the cheaper one for a customer. Holder: offered the dearer tier (an up-sell, which
// only a known holding produces). Customer without the holding: offered starter access instead.
// Control: the same service with a token Product Inventory rejects (401) yields no recommendation
// at all (502), never a holdings-free one. A recommendation that stops sending the token gets 401
// from Product Inventory on every read, so the holder's request fails instead of being up-sold.
func (s *E2ESuite) Test22_Recommendation_ReadsHoldingsWithTheServiceToken() {
	// CHF keeps the tiers clear of the EUR offerings other tests seed: an up-sell is within one currency.
	basic, plus := "e2e-rec-basic-"+uuid.New().String(), "e2e-rec-plus-"+uuid.New().String()
	s.seedTierOffering(basic, "Basic 100", 30)
	s.seedTierOffering(plus, "Plus 500", 60)
	holder := s.seedRecommendationCustomer()
	newcomer := s.seedRecommendationCustomer()
	invPort := s.freePort()
	invURL := "http://127.0.0.1:" + invPort
	s.startService("product-inventory", "productinv", "Product Inventory Service Started", "HTTP_PORT="+invPort)
	defer s.stopService("product-inventory")

	// The table is created by the service's migrations, so the product is seeded once it is up.
	invDB := s.dbConn("productinv")
	defer func() { _ = invDB.Close(s.ctx) }()
	_, err := invDB.Exec(s.ctx, `
		INSERT INTO products (id, order_id, order_item_id, customer_id, offering_id, quantity, status)
		VALUES ($1, $2, 'item-1', $3, $4, 1, 'active')`, uuid.New().String(), uuid.New().String(), holder, basic)
	s.Require().NoError(err)

	recommend := func(base, customerID string) (int, []recommendedItem) {
		body := fmt.Sprintf(`{"relatedParty":[{"id":%q,"role":"customer"}],"limit":5}`, customerID)
		req, err := http.NewRequestWithContext(s.ctx, http.MethodPost, base+"/tmf-api/recommendationManagement/v4/queryProductRecommendation", strings.NewReader(body))
		s.Require().NoError(err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		s.Require().NoError(err)
		defer func() { _ = resp.Body.Close() }()
		var out struct {
			Items []recommendedItem `json:"recommendationItem"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out.Items
	}

	// The service as deployed: reads with a token from the issuer Product Inventory trusts.
	calls, _ := s.issuer.Calls()
	scopesBefore := len(s.issuer.Scopes())
	port := s.freePort()
	s.startService("recommendation", "", "Recommendation Service Started", "HTTP_PORT="+port,
		"PRODUCT_INVENTORY_URL="+invURL, "CATALOG_CACHE_TTL=0",
		"AUTH_TOKEN_URL="+s.issuer.URL+"token", "AUTH_AUDIENCE="+apiauthtest.Audience,
		"PRODUCT_INVENTORY_CLIENT_ID=recommendation")
	defer s.stopService("recommendation") // idempotent: the explicit stop below runs first on success
	recURL := "http://127.0.0.1:" + port

	status, items := recommend(recURL, holder)
	s.Require().Equal(http.StatusCreated, status)
	s.Require().NotEmpty(items)
	s.Equal(plus, items[0].ProductOffering.ID, "a holder of Basic is offered the next tier")
	s.Equal("up-sell", items[0].RecommendationType)
	s.Equal("UPSELL_NEXT_TIER", items[0].ReasonCode)
	for _, it := range items {
		s.NotEqual(basic, it.ProductOffering.ID, "what the customer holds is never offered again")
	}
	after, _ := s.issuer.Calls()
	s.Greater(after, calls, "the service fetched a token for the holdings read")
	s.Equal(after-calls, len(s.issuer.Scopes())-scopesBefore, "every token request is recorded with its scope")
	for _, scope := range s.issuer.Scopes()[scopesBefore:] {
		s.Equal("product:read:any", scope, "no token request asks for a scope other than the holdings read")
	}

	status, items = recommend(recURL, newcomer)
	s.Require().Equal(http.StatusCreated, status)
	s.Require().NotEmpty(items)
	for _, it := range items {
		s.Equal("acquisition", it.RecommendationType, "without a holding the customer is offered access, no up-sell")
		s.Equal("STARTER_ACCESS", it.ReasonCode)
	}
	s.stopService("recommendation")

	// Control: a token Product Inventory cannot verify is answered 401, and a recommendation that
	// cannot read the holdings is refused rather than computed without them.
	rejected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": apiauthtest.Tamper(s.issuer.Token(apiauthtest.Claims{Sub: "recommendation", Scopes: []string{"product:read:any"}})),
			"token_type":   "Bearer", "expires_in": 3600,
		})
	}))
	defer rejected.Close()
	port = s.freePort()
	s.startService("recommendation", "", "Recommendation Service Started", "HTTP_PORT="+port,
		"PRODUCT_INVENTORY_URL="+invURL, "CATALOG_CACHE_TTL=0",
		"AUTH_TOKEN_URL="+rejected.URL, "AUTH_AUDIENCE="+apiauthtest.Audience,
		"PRODUCT_INVENTORY_CLIENT_ID=recommendation")
	defer s.stopService("recommendation")
	status, items = recommend("http://127.0.0.1:"+port, holder)
	s.Equal(http.StatusBadGateway, status, "a 401 from Product Inventory fails the recommendation")
	s.Empty(items)
}

type recommendedItem struct {
	RecommendationType string `json:"recommendationType"`
	ReasonCode         string `json:"reasonCode"`
	ProductOffering    struct {
		ID string `json:"id"`
	} `json:"productOffering"`
}

// seedTierOffering inserts an active, sellable Internet offering with a monthly price in CHF.
func (s *E2ESuite) seedTierOffering(id, name string, monthly float64) {
	conn := s.dbConn("catalog")
	defer func() { _ = conn.Close(s.ctx) }()
	_, err := conn.Exec(s.ctx, `
		INSERT INTO categories (id, name, is_root, lifecycle_status, last_update)
		VALUES ('e2e-category-internet', 'Internet', true, 'Active', now())
		ON CONFLICT (id) DO NOTHING`)
	s.Require().NoError(err)
	price := fmt.Sprintf(`[{"id": %q, "name": "Monthly Fee", "priceType": "recurring", "price": {"value": %.2f, "unit": "CHF"}}]`, uuid.New().String(), monthly)
	_, err = conn.Exec(s.ctx, `
		INSERT INTO product_offerings (id, name, description, lifecycle_status, is_bundle, is_sellable, product_offering_price, category_ids)
		VALUES ($1, $2, $3, 'Active', false, true, $4::jsonb, '["e2e-category-internet"]'::jsonb)`, id, name, name+" tier", price)
	s.Require().NoError(err)
}

// seedRecommendationCustomer inserts an Active Standard customer and returns its id.
func (s *E2ESuite) seedRecommendationCustomer() string {
	id := s.seedPartyCustomer(uuid.New().String(), "Active")
	s.seedCustomer(id, "Standard")
	return id
}

// startFulfilment starts Order Management (its HTTP API on the returned port) and Service Ordering
// for one test and returns the stop function. Order Decomposition and Service Activation are not
// started: the test plays the decomposition's cmd.service.order.create itself (decision on
// gap-025-product-order-cancel-e2e: the real one needs the service catalog and its replica, none of
// which the cancel path reads), and with no activation the service order stays inProgress once its
// resources are allocated, which is the state a cancel can still reach.
func (s *E2ESuite) startFulfilment() (orderPort string, stop func()) {
	orderPort = s.freePort()
	s.startService("order-management", "ordermgmt", "Order Management Service Started", "HTTP_PORT="+orderPort)
	s.startService("service-ordering", "serviceordering", "Service Ordering Service Started")
	return orderPort, func() {
		s.stopService("service-ordering")
		s.stopService("order-management")
	}
}

// completedProductOrder runs a checkout through the saga until Order Management holds the order
// `completed` and returns its id.
func (s *E2ESuite) completedProductOrder(ch *amqp.Channel) string {
	_ = ch.ExchangeDeclare("catalog_events", "topic", true, false, false, false, nil)
	offeringID := uuid.New().String()
	s.publish(ch, "catalog_events", "evt.catalog.offering.created",
		fmt.Sprintf(`{"productOffering": {"id": "%s", "name": "Cheap", "lifecycleStatus": "Active", "productOfferingPrice": [{"id": "p1", "priceType": "recurring", "price": {"unit": "EUR", "value": 10}}]}}`, offeringID))
	s.awaitCartPrice(offeringID)
	cartID := uuid.New().String()
	cartUpdated := s.bindQueue(ch, "ex.domain.commerce", "evt.cart.session.updated")
	s.publish(ch, "ex.domain.commerce", "cmd.cart.item.add",
		fmt.Sprintf(`{"cartId": "%s", "offeringId": "%s", "quantity": 1}`, cartID, offeringID))
	s.next(cartUpdated, "evt.cart.session.updated")
	s.publishAsUser(ch, "ex.domain.order", "cmd.order.checkout.submit", s.checkoutBody(cartID), "auth0|e2e-user")

	var orderID string
	s.Require().Eventually(func() bool {
		var status string
		status, orderID = s.sagaForCart(cartID)
		return status == "COMPLETED" && orderID != ""
	}, 60*time.Second, 500*time.Millisecond, "the checkout saga must end COMPLETED with an order")
	orderDB := s.dbConn("ordermgmt")
	defer func() { _ = orderDB.Close(s.ctx) }()
	s.Require().Eventually(func() bool {
		var state string
		return orderDB.QueryRow(s.ctx, "SELECT state FROM product_orders WHERE id = $1", orderID).Scan(&state) == nil && state == "completed"
	}, 30*time.Second, 250*time.Millisecond, "Order Management must complete the order")
	return orderID
}

// decompose plays Order Decomposition for orderID: the cmd.service.order.create it publishes for a
// fibre access order (one RFS_GPON item, which takes a port, a VLAN id and an ONT).
func (s *E2ESuite) decompose(ch *amqp.Channel, orderID string) {
	_ = ch.ExchangeDeclare("ex.domain.service", "topic", true, false, false, false, nil)
	s.publish(ch, "ex.domain.service", "cmd.service.order.create", fmt.Sprintf(
		`{"externalId": "%[1]s", "orderId": "%[1]s", "sagaId": "%[2]s", "customerId": "auth0|e2e-user", "serviceOrderItem": [`+
			`{"id": "1.1", "action": "add", "productOrderItemId": "1", "service": {"serviceSpecification": {"id": "RFS_GPON", "@referredType": "ResourceFacingServiceSpecification"}}}]}`,
		orderID, uuid.NewString()))
}

// cancelProductOrder posts the TMF622 CancelProductOrder of orderID with the operator's scope and
// returns the status and the body.
func (s *E2ESuite) cancelProductOrder(orderPort, orderID string) (int, map[string]any) {
	raw, err := json.Marshal(map[string]any{"productOrder": map[string]any{"id": orderID}, "cancellationReason": "e2e"})
	s.Require().NoError(err)
	req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+orderPort+"/tmf-api/productOrderingManagement/v4/cancelProductOrder", bytes.NewReader(raw))
	s.Require().NoError(err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+s.issuer.Token(apiauthtest.Claims{Sub: "e2e-operator", Scopes: []string{"order:cancel:any", "order:read:any"}}))
	resp, err := http.DefaultClient.Do(req)
	s.Require().NoError(err)
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	s.Require().NoError(json.NewDecoder(resp.Body).Decode(&out))
	return resp.StatusCode, out
}

// getProductOrderState reads the order's state through the API (an operator token).
func (s *E2ESuite) getProductOrderState(orderPort, orderID string) string {
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+orderPort+"/tmf-api/productOrderingManagement/v4/productOrder/"+orderID, nil)
	s.Require().NoError(err)
	req.Header.Set("Authorization", "Bearer "+s.issuer.Token(apiauthtest.Claims{Sub: "e2e-operator", Scopes: []string{"order:read:any"}}))
	resp, err := http.DefaultClient.Do(req)
	s.Require().NoError(err)
	defer func() { _ = resp.Body.Close() }()
	s.Require().Equal(http.StatusOK, resp.StatusCode)
	var out struct {
		State string `json:"state"`
	}
	s.Require().NoError(json.NewDecoder(resp.Body).Decode(&out))
	return out.State
}

// serviceOrderState returns the state and id of the service order of a product order ("" if none).
func (s *E2ESuite) serviceOrderState(orderID string) (state, id string) {
	db := s.dbConn("serviceordering")
	defer func() { _ = db.Close(s.ctx) }()
	if err := db.QueryRow(s.ctx, "SELECT state, id::text FROM service_orders WHERE external_id = $1", orderID).Scan(&state, &id); err != nil {
		return "", ""
	}
	return state, id
}

// heldPoolItems counts the pool resources held by the resource orders of a service order (their
// external ids are "<service order id>:<item id>").
func (s *E2ESuite) heldPoolItems(serviceOrderID string) int {
	db := s.dbConn("resourcealloc")
	defer func() { _ = db.Close(s.ctx) }()
	var n int
	s.Require().NoError(db.QueryRow(s.ctx, `
		SELECT count(*) FROM pool_items p
		JOIN resource_order_items i ON i.id = p.allocated_item_id
		JOIN resource_orders o ON o.id = i.resource_order_id
		WHERE o.external_id LIKE $1 AND o.state = 'completed'`, serviceOrderID+":%").Scan(&n))
	return n
}

// resourceOrdersOf counts the resource orders (any state) of a service order.
func (s *E2ESuite) resourceOrdersOf(serviceOrderID string) int {
	db := s.dbConn("resourcealloc")
	defer func() { _ = db.Close(s.ctx) }()
	var n int
	s.Require().NoError(db.QueryRow(s.ctx, "SELECT count(*) FROM resource_orders WHERE external_id LIKE $1", serviceOrderID+":%").Scan(&n))
	return n
}

// Test23: a customer-visible cancel of a completed product order (TMF622 cancelProductOrder)
// reaches the service order through evt.order.management.cancelled: the service order, in
// progress with its port, VLAN id and ONT allocated, ends cancelled and the three go back to the
// pools.
func (s *E2ESuite) Test23_CancelProductOrder_CancelsTheServiceOrderAndReleasesItsPoolResources() {
	orderPort, stop := s.startFulfilment()
	defer stop()
	conn, err := amqp.Dial(s.rabbitURL)
	s.Require().NoError(err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	s.Require().NoError(err)
	defer func() { _ = ch.Close() }()

	orderID := s.completedProductOrder(ch)
	s.decompose(ch, orderID)

	var serviceOrderID string
	s.Require().Eventually(func() bool {
		var state string
		state, serviceOrderID = s.serviceOrderState(orderID)
		return state == "inProgress" && s.heldPoolItems(serviceOrderID) == 3
	}, 60*time.Second, 500*time.Millisecond, "the service order must be in progress holding a port, a VLAN id and an ONT")

	status, answer := s.cancelProductOrder(orderPort, orderID)
	s.Require().Equal(http.StatusCreated, status, "%v", answer)
	s.Equal("done", answer["state"])
	s.Equal("cancelled", s.getProductOrderState(orderPort, orderID))

	s.Require().Eventually(func() bool {
		state, _ := s.serviceOrderState(orderID)
		return state == "cancelled" && s.heldPoolItems(serviceOrderID) == 0
	}, 60*time.Second, 500*time.Millisecond, "the service order must end cancelled and its pool resources be released")
}

// Test24: a cancel that is quicker than the decomposition is not lost: Service Ordering records it,
// and the service order the decomposition commands afterwards is stored cancelled with nothing
// requested from Resource Allocation.
func (s *E2ESuite) Test24_CancelProductOrderBeforeTheServiceOrderExists_TheLaterCreateIsStoredCancelled() {
	orderPort, stop := s.startFulfilment()
	defer stop()
	conn, err := amqp.Dial(s.rabbitURL)
	s.Require().NoError(err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	s.Require().NoError(err)
	defer func() { _ = ch.Close() }()
	_ = ch.ExchangeDeclare("ex.domain.resource", "topic", true, false, false, false, nil)
	resourceCmds := s.bindQueue(ch, "ex.domain.resource", "cmd.resource.order.create")

	orderID := s.completedProductOrder(ch)
	status, answer := s.cancelProductOrder(orderPort, orderID)
	s.Require().Equal(http.StatusCreated, status, "%v", answer)
	s.Equal("cancelled", s.getProductOrderState(orderPort, orderID))

	// Service Ordering found no service order and recorded the cancel.
	db := s.dbConn("serviceordering")
	defer func() { _ = db.Close(s.ctx) }()
	s.Require().Eventually(func() bool {
		var n int
		return db.QueryRow(s.ctx, "SELECT count(*) FROM cancelled_product_orders WHERE external_id = $1", orderID).Scan(&n) == nil && n == 1
	}, 60*time.Second, 250*time.Millisecond, "Service Ordering must record the cancel that found no service order")

	// The decomposition's command arrives late: the order is stored cancelled and nothing is allocated.
	s.decompose(ch, orderID)
	var serviceOrderID string
	s.Require().Eventually(func() bool {
		var state string
		state, serviceOrderID = s.serviceOrderState(orderID)
		return state == "cancelled"
	}, 60*time.Second, 250*time.Millisecond, "the late create must be stored cancelled")
	var requests int
	s.Require().NoError(db.QueryRow(s.ctx, "SELECT count(*) FROM resource_requests WHERE service_order_id = $1", serviceOrderID).Scan(&requests))
	s.Zero(requests, "no resource order is requested for a cancelled order")
	s.Zero(s.resourceOrdersOf(serviceOrderID), "Resource Allocation holds no order of it")
	s.Zero(s.heldPoolItems(serviceOrderID))
	for {
		select {
		case d := <-resourceCmds:
			s.NotContains(string(d.Body), serviceOrderID, "no cmd.resource.order.create may be sent for it")
			continue
		case <-time.After(2 * time.Second):
		}
		break
	}
}
