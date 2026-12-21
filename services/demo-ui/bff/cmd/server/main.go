package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	rabbitmqpkg "tmf/pkg/rabbitmq"
	"tmf/services/demo-ui/bff/internal/auth"
	"tmf/services/demo-ui/bff/internal/config"
	"tmf/services/demo-ui/bff/internal/events"
	httpTransport "tmf/services/demo-ui/bff/internal/transport/http"
	"tmf/services/demo-ui/bff/internal/transport/rabbitmq"

	"github.com/gorilla/websocket"
)

var upgrader = websocket.Upgrader{
	EnableCompression: true,
	CheckOrigin: func(r *http.Request) bool {
		return true // Allow all origins for demo
	},
}

var (
	newClientFunc   = rabbitmq.NewClient
	newConsumerFunc = func(url, exchange, queue string, opts ...rabbitmqpkg.ConsumerOption) (rabbitmqpkg.Consumer, error) {
		return rabbitmqpkg.NewConsumer(url, exchange, queue, append(opts, rabbitmqpkg.WithMessageTimeout(30*time.Second))...)
	}
	listenAndServeFunc     = func(srv *http.Server) error { return srv.ListenAndServe() }
	shutdownFunc           = func(srv *http.Server, ctx context.Context) error { return srv.Shutdown(ctx) }
	newAuthValidatorFunc   = newAuthValidator
	startDebugConsumerFunc = func(dc *rabbitmq.DebugConsumer, exchange string) error { return dc.StartSubscribing(exchange) }
)

// newAuthValidator builds the JWT validator for the configured issuer: Auth0 by
// default, the dev-only local issuer when AUTH_ISSUER_MODE=local.
func newAuthValidator(cfg *config.Config) (auth.TokenValidator, error) {
	if cfg.AuthIssuerMode == config.IssuerModeLocal {
		log.Printf("WARNING: trusting the local dev token issuer at %s (AUTH_ISSUER_MODE=local); never use outside local development", cfg.AuthIssuerURL)
		return auth.NewLocalValidator(cfg.AuthIssuerURL, cfg.Auth0Audience)
	}
	return auth.NewAuth0Validator(cfg.Auth0Domain, cfg.Auth0Audience)
}

// fatalf reports an unrecoverable startup/runtime error and exits; a variable so
// tests can observe it instead of terminating the test binary.
var fatalf = log.Fatalf

func main() {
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
	go hub.Run()

	// 4b. Initialize New Event Hub (Global)
	eventHub := events.NewHub()

	// 4c. Start RabbitMQ Consumer for Events
	eventConsumer, err := newConsumerFunc(cfg.RabbitMQURL, "catalog_events", "q.bff.events")
	if err != nil {
		return fmt.Errorf("failed to create event consumer: %w", err)
	}
	go eventHub.StartConsumer(eventConsumer)

	// 5. Set broadcaster on RPC client for debug reply forwarding
	rpcClient.SetBroadcaster(hub)

	// 6. Initialize Debug Consumer
	debugConsumer := rabbitmq.NewDebugConsumer(rpcClient, hub)
	// Read the seam before spawning: a goroutine must not race with a test
	// restoring the package variable.
	startDebugConsumer := startDebugConsumerFunc
	go func() {
		if err := startDebugConsumer(debugConsumer, "tmf.events"); err != nil {
			log.Printf("Failed to start debug subscriber: %v", err)
		}
	}()

	// 7. Register WebSocket routes
	mux.HandleFunc("/ws/debug", func(w http.ResponseWriter, req *http.Request) {
		hub.ServeWs(w, req)
	})
	// NEW Route for specific event streaming
	mux.HandleFunc("/ws/events", func(w http.ResponseWriter, req *http.Request) {
		// Upgrade HTTP connection
		conn, err := upgrader.Upgrade(w, req, nil)
		if err != nil {
			log.Println("Upgrade error:", err)
			return
		}

		// TODO: Extract proper CorrelationID or UserID from Token
		// For now, generate a temporary ID or use a query param
		clientID := req.URL.Query().Get("id")
		if clientID == "" {
			clientID = "unknown-" + time.Now().UTC().String()
		}

		// Register with Global Event Hub
		eventHub.Register(clientID, conn)

		// Keep connection alive (Hub handles writes, we handle read/Ping)
		// closeHandler/readLoop needed here ideally
	})

	// 8. Register API Routes
	handler := httpTransport.NewHandler(rpcClient, hub)
	handler.RegisterRoutes(mux)

	// 9. Construct Middleware Chain
	// Auth applies only to /api routes. Within /api, the Check Availability
	// (qualification) endpoints are public: anonymous callers are allowed, while
	// an authenticated caller still has their identity parsed (best-effort) for
	// customer-specific pricing. Every other /api route requires a valid JWT.
	authMiddleware := auth.EnsureValidToken(authValidator, cfg.Auth0Domain, cfg.Auth0Audience)
	optionalAuth := auth.OptionalToken(authValidator)

	// Wrap mux with Auth middleware selectively
	var authenticatedHandler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case !strings.HasPrefix(r.URL.Path, "/api"):
			// Non-API routes (e.g. WebSocket upgrades) are not auth-gated here.
			mux.ServeHTTP(w, r)
		case auth.IsPublicRoute(r.Method, r.URL.Path):
			optionalAuth(mux).ServeHTTP(w, r)
		default:
			authMiddleware(mux).ServeHTTP(w, r)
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
		log.Printf("BFF Server listening on port %s", cfg.Port)
		if err := listenAndServe(srv); err != nil && !errors.Is(err, http.ErrServerClosed) {
			fatal("listen: %s\n", err)
		}
	}()

	// Listen for the interrupt signal.
	<-ctx.Done()

	// Restore default behavior on the interrupt signal and notify user of shutdown.
	stop()
	log.Println("shutting down gracefully, press Ctrl+C again to force")

	// End the debug subscription and release its AMQP channel before the
	// connection closes (rpcClient.Close is deferred in run).
	debugConsumer.Stop()

	// The context is used to inform the server it has 5 seconds to finish
	// the request it is currently handling
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := shutdownFunc(srv, ctx); err != nil {
		return fmt.Errorf("server forced to shutdown: %w", err)
	}

	log.Println("Server exiting")
	return nil
}
