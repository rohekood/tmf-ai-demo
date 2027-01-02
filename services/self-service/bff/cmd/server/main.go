package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"tmf/pkg/apiauth"
	rabbitmqpkg "tmf/pkg/rabbitmq"
	"tmf/services/self-service/bff/internal/auth"
	"tmf/services/self-service/bff/internal/config"
	"tmf/services/self-service/bff/internal/events"
	"tmf/services/self-service/bff/internal/identity"
	"tmf/services/self-service/bff/internal/logx"
	httpTransport "tmf/services/self-service/bff/internal/transport/http"
	"tmf/services/self-service/bff/internal/transport/rabbitmq"
)

var (
	newClientFunc          = rabbitmq.NewClient
	newConsumerFunc        = newEventConsumer
	listenAndServeFunc     = func(srv *http.Server) error { return srv.ListenAndServe() }
	shutdownFunc           = func(srv *http.Server, ctx context.Context) error { return srv.Shutdown(ctx) }
	newAuthValidatorFunc   = newAuthValidator
	debugLostFunc          = func(ds *rabbitmq.DebugSubscriber) <-chan error { return ds.Lost() }
	startDebugConsumerFunc = func(dc *rabbitmq.DebugConsumer, exchange string) error { return dc.StartSubscribing(exchange) }
)

// connConsumer is a consumer that owns its dedicated AMQP connection: Close
// releases both.
type connConsumer struct {
	rabbitmqpkg.Consumer
	conn *amqp.Connection
}

func (c *connConsumer) Close() error {
	err := c.Consumer.Close()
	if cerr := c.conn.Close(); err == nil && !errors.Is(cerr, amqp.ErrClosed) {
		err = cerr
	}
	return err
}

// eventsMessageTimeout bounds each events handler call.
// orderManagementScope is the operator scope of Order Management's read API that the BFF's service
// credential is granted (it reads any order and applies the customer scoping itself).
const orderManagementScope = "order:read:any"

// orderManagementCancelScope is the operator scope of Order Management's cancel that the BFF's
// service credential is granted for POST /api/me/orders/{id}/cancel; the BFF checks the order is the
// caller's first. It is a token of its own so the read token never carries it.
const orderManagementCancelScope = "order:cancel:any"

// orderManagementTerminateScope is the operator scope of Order Management's product termination
// that the BFF's service credential is granted for POST /api/me/products/{id}/terminate; the BFF
// checks the product is the caller's first.
const orderManagementTerminateScope = "order:create:any"

// productInventoryScope is the operator scope of Product Inventory's read API that the BFF's
// service credential is granted (it reads any customer's products and applies the customer
// scoping itself).
const productInventoryScope = "product:read:any"

// appointmentScope are the operator scopes of Appointment Management's API that the BFF's service
// credential is granted: read (slot search, listing an order's appointment), create (booking) and
// update (cancel and reschedule the caller's own appointment). The BFF checks the order is the
// caller's before any of them (the service cannot).
const appointmentScope = "appointment:read:any appointment:create:any appointment:update:any"

const eventsMessageTimeout = 30 * time.Second

// customerEventsExchange is the exchange evt.customer.deleted is published on.
const customerEventsExchange = "customer.events"

// newIdentityProvider builds the identity provider port adapter the configuration names. The mock is
// a test double (config.Validate already refused it in production unless allowed).
func newIdentityProvider(cfg *config.Config) identity.Provider {
	if cfg.Identity.Provider == config.IdentityProviderMock {
		slog.Warn("the identity provider is the mock: app_metadata.customer_id goes nowhere real")
		return identity.NewMock()
	}
	return identity.NewAuth0(cfg.Auth0Domain, cfg.Identity.ClientID, cfg.Identity.ClientSecret)
}

// eventsConnectionName is the connection_name the broker UI shows for the events
// consumer's connection; the RPC client's is tmf-bff-rpc (see the rabbitmq package).
const eventsConnectionName = "tmf-bff-events"

// dialNamed is amqp.Dial with the connection_name client property set.
func dialNamed(url, name string) (*amqp.Connection, error) {
	props := amqp.NewConnectionProperties()
	props.SetClientConnectionName(name)
	return amqp.DialConfig(url, amqp.Config{Properties: props})
}

// sharedEventsQueue is the durable queue the broker topology provisions for
// EVENTS_QUEUE_MODE=shared.
const sharedEventsQueue = "q.bff.events"

// newEventConsumer opens a dedicated connection for the events consumer so a
// broker drop can be observed: the shared consumer's delivery loop ends
// silently when the broker closes the connection, and the BFF does not retry.
// The returned channel receives the connection's close error (nil when the
// connection is closed by Close) so run() can exit and let the orchestrator
// restart the pod.
//
// An empty queue selects the per-replica fan-out consumer (an exclusive,
// auto-delete, server-named queue bound to rabbitmq.EventBindings; the exchange
// argument is then unused because the bindings name the exchanges); a queue name
// consumes that provisioned shared queue.
func newEventConsumer(url, exchange, queue string, opts ...rabbitmqpkg.ConsumerOption) (rabbitmqpkg.Consumer, <-chan *amqp.Error, error) {
	conn, err := dialNamed(url, eventsConnectionName)
	if err != nil {
		return nil, nil, err
	}
	if queue == "" {
		return newFanoutEventConsumer(conn)
	}
	c, err := rabbitmqpkg.NewConsumerWithConnection(conn, exchange, queue, append(opts, rabbitmqpkg.WithMessageTimeout(eventsMessageTimeout))...)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return &connConsumer{Consumer: c, conn: conn}, conn.NotifyClose(make(chan *amqp.Error, 1)), nil
}

// newFanoutEventConsumer wraps the per-replica fan-out consumer on its dedicated
// connection. A channel the broker closes without the connection going away is
// turned into a connection loss (the connection is closed), so run() exits and
// the pod restarts with a fresh queue.
func newFanoutEventConsumer(conn *amqp.Connection) (rabbitmqpkg.Consumer, <-chan *amqp.Error, error) {
	c, err := rabbitmq.NewFanoutConsumer(conn, rabbitmq.EventBindings, os.Getenv("RABBITMQ_PASSIVE_DECLARE") == "true", eventsMessageTimeout, closeOnLost(conn))
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return &connConsumer{Consumer: c, conn: conn}, conn.NotifyClose(make(chan *amqp.Error, 1)), nil
}

// closeOnLost returns the callback that turns a lost delivery channel into a
// connection loss: it closes conn, which run() observes through NotifyClose.
func closeOnLost(conn *amqp.Connection) func(error) {
	return func(error) { _ = conn.Close() }
}

// newAuthValidator builds the JWT validator for the configured issuer: Auth0 by
// default, the dev-only local issuer when AUTH_ISSUER_MODE=local.
func newAuthValidator(cfg *config.Config) (auth.TokenValidator, error) {
	if cfg.AuthIssuerMode == config.IssuerModeLocal {
		slog.Warn("trusting the local dev token issuer (AUTH_ISSUER_MODE=local); never use outside local development", "issuer_url", cfg.AuthIssuerURL)
		return auth.NewLocalValidator(cfg.AuthIssuerURL, cfg.Auth0Audience)
	}
	return auth.NewAuth0Validator(cfg.Auth0Domain, cfg.Auth0Audience)
}

// fatalf reports an unrecoverable startup/runtime error and exits; a variable so
// tests can observe it instead of terminating the test binary.
var fatalf = logx.Fatalf

func main() {
	logx.Init(os.Stdout)
	if err := run(); err != nil {
		fatalf("%v", err)
	}
}

func run() error {
	// 0. Load Config
	cfg := config.Load()
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	// Match the email claim namespace the Auth0 tenant emits.
	auth.EmailClaimKey = cfg.EmailClaimKey

	// 1. Initialize RabbitMQ RPC Client
	rpcClient, err := newClientFunc(cfg.RabbitMQURL)
	if err != nil {
		return fmt.Errorf("failed to connect to RabbitMQ: %w", err)
	}
	defer rpcClient.Close()

	// 2. Initialize Mux
	mux := http.NewServeMux()

	// 3. Initialize Auth Validator (used by both WebSocket and API routes)
	authValidator, err := newAuthValidatorFunc(cfg)
	if err != nil {
		return fmt.Errorf("failed to initialize auth validator: %w", err)
	}

	// 4. Initialize WebSocket Hub (Legacy Debug + New Event)
	hub := httpTransport.NewHub()
	hub.SetTokenValidator(authValidator)
	hub.SetAllowedOrigins(cfg.WSAllowedOrigins)
	// Rate limits (nil when RATE_LIMIT_ENABLED=false): per user and per client
	// address on /api, per address and per user on websocket connects, per
	// connection on websocket data frames.
	limiter := httpTransport.NewRateLimiter(cfg.RateLimit)
	hub.SetRateLimiter(limiter)
	slog.Info("rate limiting", "enabled", cfg.RateLimit.Enabled, "user", cfg.RateLimit.User, "ip", cfg.RateLimit.IP,
		"ws_connect", cfg.RateLimit.WSConnect, "ws_message", cfg.RateLimit.WSMessage,
		"max_keys", cfg.RateLimit.MaxKeys, "trusted_proxies", len(cfg.RateLimit.TrustedProxies))
	cfg.RateLimit.LogTrustedProxies(slog.Default())
	// 4a. Debug consumer: runs only while a /ws/debug client is connected. The hub
	// calls Reconcile when its first client arrives or its last one leaves. The
	// hook is set before Run starts; the seam is read here so a goroutine does not
	// race with a test restoring the package variable.
	debugSub := rabbitmq.NewDebugSubscriber(rpcClient, hub, hub.Active, startDebugConsumerFunc, "tmf.events")
	debugLost := debugLostFunc(debugSub)
	hub.SetActivityHook(debugSub.Reconcile)

	go hub.Run()

	// 4b. Initialize New Event Hub (Global)
	eventHub := events.NewHub()

	// 4c. Start RabbitMQ Consumer for Events
	// Shared mode (default) consumes the provisioned durable queue (one replica only).
	// Exclusive mode (opt-in): an empty queue name makes newEventConsumer declare this
	// replica's own exclusive queue, so every replica receives every event.
	eventsQueue := sharedEventsQueue
	if !cfg.EventsShared() {
		eventsQueue = ""
	}
	eventConsumer, eventLost, err := newConsumerFunc(cfg.RabbitMQURL, "catalog_events", eventsQueue)
	if err != nil {
		return fmt.Errorf("failed to create event consumer: %w", err)
	}
	defer func() { _ = eventConsumer.Close() }()
	go eventHub.StartConsumer(eventConsumer)

	// 5. Set broadcaster on RPC client for debug reply forwarding
	rpcClient.SetBroadcaster(hub)

	// 7. Register WebSocket routes
	mux.Handle("/ws/debug", limiter.WSConnect(http.HandlerFunc(hub.ServeWs)))
	// Per-user event streaming: origin-checked, JWT-authenticated, client id = token sub.
	mux.Handle("/ws/events", limiter.WSConnect(httpTransport.NewEventsHandler(authValidator,
		httpTransport.NewWSUpgrader(cfg.WSAllowedOrigins), eventHub, httpTransport.WithRateLimiter(limiter))))

	// 7b. Liveness and readiness probes (unauthenticated, outside /api). Readiness
	// follows the RPC connection, which the RPC client re-dials by itself.
	httpTransport.RegisterHealthRoutes(mux, rpcClient.Connected)
	// 7c. Rate limit rejection counters for the in-cluster scraper (not proxied by nginx).
	httpTransport.RegisterMetricsRoute(mux, limiter)

	// 8. Register API Routes
	handler := httpTransport.NewHandler(rpcClient, hub)
	handler.EnableCreditPrecheck(cfg.CreditPrecheckEnabled)
	slog.Info("checkout credit pre-check", "enabled", cfg.CreditPrecheckEnabled)
	handler.EnablePaymentCapture(cfg.Payment.Provider, cfg.Payment.PublishableKey)
	if cfg.Payment.Mock() {
		slog.Warn("the payment capture is the mock: it issues test tokens and no money moves", "provider", cfg.Payment.Provider)
	}
	handler.EnableProductInventory(cfg.ProductInventoryURL)
	// Product Inventory answers a bearer token only: the BFF reads as itself (product:read:any) and
	// scopes every read to the caller's customer (relatedParty.id from the verified JWT).
	handler.SetProductInventoryTokenSource(&apiauth.ClientCredentials{
		TokenURL: cfg.TokenURL(), ClientID: cfg.ProductInventoryClientID, ClientSecret: cfg.ProductInventoryClientSecret,
		Audience: cfg.Auth0Audience, Scope: productInventoryScope,
	})
	handler.EnableOrderManagement(cfg.OrderManagementURL)
	// Order Management answers a bearer token only: the BFF reads as itself (order:read:any) and
	// does the customer scoping on /api/me/orders; the token is fetched on demand and cached.
	handler.SetOrderManagementTokenSource(&apiauth.ClientCredentials{
		TokenURL: cfg.TokenURL(), ClientID: cfg.OrderManagementClientID, ClientSecret: cfg.OrderManagementClientSecret,
		Audience: cfg.Auth0Audience, Scope: orderManagementScope,
	})
	handler.SetOrderCancelTokenSource(&apiauth.ClientCredentials{
		TokenURL: cfg.TokenURL(), ClientID: cfg.OrderManagementClientID, ClientSecret: cfg.OrderManagementClientSecret,
		Audience: cfg.Auth0Audience, Scope: orderManagementCancelScope,
	})
	handler.EnableProductTermination(cfg.OrderManagementURL)
	handler.SetProductTerminationTokenSource(&apiauth.ClientCredentials{
		TokenURL: cfg.TokenURL(), ClientID: cfg.OrderManagementClientID, ClientSecret: cfg.OrderManagementClientSecret,
		Audience: cfg.Auth0Audience, Scope: orderManagementTerminateScope,
	})
	handler.EnableAppointment(cfg.AppointmentURL)
	// Appointment Management answers a bearer token only: the BFF books as itself after its own
	// order-owner check.
	handler.SetAppointmentTokenSource(&apiauth.ClientCredentials{
		TokenURL: cfg.TokenURL(), ClientID: cfg.AppointmentClientID, ClientSecret: cfg.AppointmentClientSecret,
		Audience: cfg.Auth0Audience, Scope: appointmentScope,
	})
	handler.EnableRecommendation(cfg.RecommendationURL)

	// Identity provider sync (off unless IDENTITY_PROVIDER is set): write app_metadata.customer_id
	// after provisioning, and clear it on erasure when IDENTITY_ERASURE_QUEUE names the queue (off by
	// default: the broker declares queues passively, so the queue is provisioned first).
	var erasureLost <-chan *amqp.Error
	if cfg.Identity.Enabled() {
		identitySync := identity.NewSyncer(newIdentityProvider(cfg))
		defer identitySync.Close()
		handler.SetIdentitySync(identitySync)
		if cfg.Identity.ErasureQueue != "" {
			erasureConsumer, lost, err := newConsumerFunc(cfg.RabbitMQURL, customerEventsExchange, cfg.Identity.ErasureQueue)
			if err != nil {
				return fmt.Errorf("failed to create erasure consumer %s: %w", cfg.Identity.ErasureQueue, err)
			}
			defer func() { _ = erasureConsumer.Close() }()
			if err := identitySync.Bind(erasureConsumer); err != nil {
				return fmt.Errorf("failed to subscribe %s: %w", cfg.Identity.ErasureQueue, err)
			}
			erasureLost = lost
		}
		slog.Info("identity provider sync", "provider", cfg.Identity.Provider, "erasure_queue", cfg.Identity.ErasureQueue)
	}
	handler.RegisterRoutes(mux)

	// 9. Construct Middleware Chain
	// Auth applies only to /api routes. Within /api, the Check Availability
	// (qualification) endpoints are public: anonymous callers are allowed, while
	// an authenticated caller still has their identity parsed (best-effort) for
	// customer-specific pricing. Every other /api route requires a valid JWT.
	authMiddleware := auth.EnsureValidToken(authValidator, cfg.Auth0Domain, cfg.Auth0Audience)
	optionalAuth := auth.OptionalToken(authValidator)

	// Every /api request passes three stages in order: limiter.PreAuth (a coarse
	// per-address ceiling, counted before the token is checked so failed
	// authentication is bounded), then authentication, then limiter.API (after
	// authentication, so it sees the caller's identity: per user for a valid
	// token, per client address otherwise).
	apiMux := limiter.API(mux)
	publicAPI := limiter.PreAuth(optionalAuth(apiMux))
	protectedAPI := limiter.PreAuth(authMiddleware(apiMux))

	// Wrap mux with Auth middleware selectively
	var authenticatedHandler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case !strings.HasPrefix(r.URL.Path, "/api"):
			// Non-API routes (e.g. WebSocket upgrades) are not auth-gated here.
			mux.ServeHTTP(w, r)
		case auth.IsPublicRoute(r.Method, r.URL.Path):
			publicAPI.ServeHTTP(w, r)
		default:
			protectedAPI.ServeHTTP(w, r)
		}
	})

	// Apply Global Middlewares (executed in reverse order of chaining)
	// Recoverer -> Logger -> CORS -> AuthenticatedHandler -> Mux
	finalHandler := httpTransport.Chain(
		authenticatedHandler,
		httpTransport.CORSMiddleware,
		httpTransport.LoggerMiddleware,
		httpTransport.RecovererMiddleware,
	)

	// 10. Start Server with Graceful Shutdown
	// Create a context that listens for the interrupt signal from the OS.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{
		Addr:    ":" + cfg.Port,
		Handler: finalHandler,
	}

	// Initializing the server in a goroutine so that
	// it won't block the graceful shutdown handling below
	listenAndServe, fatal := listenAndServeFunc, fatalf
	go func() {
		slog.Info("BFF Server listening", "port", cfg.Port)
		if err := listenAndServe(srv); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fatal("listen: %s", err)
		}
	}()

	// Wait for the interrupt signal or for the broker to drop one of the
	// consumers. There is no in-process reconnect for them (the RPC client
	// reconnects itself), so a loss exits non-zero: the orchestrator restarts the
	// pod, which re-establishes every subscription, and the /ws clients reconnect.
	var brokerLost error
	select {
	case <-ctx.Done():
	case e := <-eventLost:
		brokerLost = brokerLoss("events consumer", e)
	case e := <-erasureLost:
		brokerLost = brokerLoss("identity erasure consumer", e)
	case err := <-debugLost:
		brokerLost = err
	}
	if brokerLost != nil {
		slog.Error("broker connection lost, exiting so the orchestrator restarts the BFF", "error", brokerLost)
	}

	// Restore default behavior on the interrupt signal and notify user of shutdown.
	stop()
	slog.Info("shutting down gracefully, press Ctrl+C again to force")

	// End the debug subscription and release its AMQP channel before the
	// connection closes (rpcClient.Close is deferred in run).
	debugSub.Stop()

	// The context is used to inform the server it has 5 seconds to finish
	// the request it is currently handling
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := shutdownFunc(srv, ctx); err != nil {
		// Keep the broker-loss reason (nil when the exit was a signal): it is why the
		// BFF is restarting, and errors.Join drops a nil operand.
		return errors.Join(brokerLost, fmt.Errorf("server forced to shutdown: %w", err))
	}

	slog.Info("Server exiting")
	return brokerLost
}

// brokerLoss names what was lost and the amqp NotifyClose reason (nil when the
// notify channel was closed without one).
func brokerLoss(what string, reason *amqp.Error) error {
	if reason == nil {
		return fmt.Errorf("%s: broker connection closed without a reason", what)
	}
	return fmt.Errorf("%s: broker connection lost: %w", what, reason)
}
