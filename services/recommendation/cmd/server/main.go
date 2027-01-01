// Command server runs the Recommendation service: the TMF680 queryProductRecommendation REST API
// returning rule-based up-sell and cross-sell offers. The service is stateless and read-only: it
// owns no database and declares no RabbitMQ queue. It reads the catalog and the customer over
// the RPC queries those services already answer, and the customer's products over Product
// Inventory's REST API.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"tmf/pkg/apiauth"
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/rabbitmq"
	"tmf/services/recommendation/internal/adapter/cache"
	"tmf/services/recommendation/internal/adapter/handler"
	"tmf/services/recommendation/internal/adapter/inventory"
	"tmf/services/recommendation/internal/adapter/rpc"
	"tmf/services/recommendation/internal/usecase"
)

// connectionName is the label the broker UI lists the RPC connection under.
const connectionName = "tmf-recommendation-rpc"

// defaults of the configuration.
const (
	defaultRabbitURL        = "amqp://guest:guest@localhost:5672/"
	defaultInventoryURL     = "http://localhost:8085"
	inventoryRequestTimeout = 5 * time.Second
	// inventoryScope is the operator scope of Product Inventory's read API that the service's
	// credential is granted: it reads the products of whichever customer is being served.
	inventoryScope = "product:read:any"
	// defaultCatalogCacheTTL bounds how stale a recommendation's view of the catalog can be.
	defaultCatalogCacheTTL = "30s"
)

// rpcClient is what run needs from the RPC client.
type rpcClient interface {
	rpc.Requester
	Connection() *amqp.Connection
	Close() error
}

// Seams for tests: the process exit, the RPC client, the HTTP bind, the clock and the id source.
var (
	exit         = os.Exit
	newRPCClient = func(url string) (rpcClient, error) {
		c, err := rabbitmq.NewRPCClient(url, rabbitmq.WithConnectionName(connectionName))
		if err != nil {
			return nil, err
		}
		return c, nil
	}
	listen = health.Listen
	now    = time.Now
	newID  = randomID
)

// defaultPort is the HTTP port unless HTTP_PORT says otherwise; a variable so tests can point it
// at their sentinel port.
var defaultPort = "8080"

// randomID is a 128-bit random hex id for the query resources.
func randomID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // never fails on supported platforms
	return hex.EncodeToString(b)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Getenv); err != nil {
		slog.Error("Fatal error", "error", err)
		exit(1)
	}
}

// run wires the service and blocks until ctx is cancelled. Configuration: RABBITMQ_URL (the
// broker the catalog and customer queries go through), PRODUCT_INVENTORY_URL (Product Inventory's
// base URL, default http://localhost:8085) and the service credential it is read with
// (AUTH_TOKEN_URL, the issuer's token endpoint; AUTH_AUDIENCE, the API audience;
// PRODUCT_INVENTORY_CLIENT_ID and PRODUCT_INVENTORY_CLIENT_SECRET, the secret empty only for the
// unauthenticated dev-auth issuer; the first three are required), CATALOG_CACHE_TTL (how long one catalog read is
// reused, a Go duration, default 30s; 0 reads the catalog on every request) and HTTP_PORT
// (default 8080). The AI re-ranking of the rule candidates is off unless RECOMMENDATION_RANKER selects
// a provider (see rankerFromEnv).
func run(ctx context.Context, getEnv func(string) string) error {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	rabbitURL := orDefault(getEnv("RABBITMQ_URL"), defaultRabbitURL)
	inventoryURL := orDefault(getEnv("PRODUCT_INVENTORY_URL"), defaultInventoryURL)
	// Product Inventory answers a bearer token only: the service reads as itself, with a service
	// credential, and does not start without one.
	tokens, err := serviceCredential(getEnv)
	if err != nil {
		return err
	}
	// The port must be an integer in 1-65535: 0 would let the kernel pick a port nothing can
	// reach. Tests that need a kernel-assigned port rewrite the address in the listen seam.
	port, err := httpport.Resolve(getEnv("HTTP_PORT"), defaultPort)
	if err != nil {
		return err
	}

	cacheTTL, err := time.ParseDuration(orDefault(getEnv("CATALOG_CACHE_TTL"), defaultCatalogCacheTTL))
	if err != nil || cacheTTL < 0 {
		return fmt.Errorf("invalid CATALOG_CACHE_TTL %q: want a non-negative duration such as 30s", getEnv("CATALOG_CACHE_TTL"))
	}

	rk, err := rankerFromEnv(getEnv)
	if err != nil {
		return err
	}

	client, err := newRPCClient(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to connect to RabbitMQ: %w", err)
	}
	defer func() { _ = client.Close() }()

	svc := usecase.New(
		cache.NewCatalog(rpc.NewCatalog(client, now), cacheTTL, now),
		rpc.NewCustomers(client),
		inventory.New(inventoryURL, &http.Client{Timeout: inventoryRequestTimeout}, tokens),
		rankerOptions(rk)...,
	)

	// One HTTP server: the REST API and the probes. The service has no database, so readiness
	// is the broker connection the queries need.
	mux := http.NewServeMux()
	handler.NewHTTP(svc, newID).Register(mux)
	probes := health.New(func(context.Context) error { return nil }, client.Connection).Handler()
	for _, p := range []string{"GET /healthz", "GET /readyz", "GET /health"} {
		mux.Handle(p, probes)
	}
	srv, err := listen(":"+port, mux)
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer srv.Close()

	slog.Info("Recommendation Service Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}

// serviceCredential is the client-credentials token source for Product Inventory, built from the
// environment; a missing token URL, audience or client id is an error.
func serviceCredential(getEnv func(string) string) (*apiauth.ClientCredentials, error) {
	for _, k := range []string{"AUTH_TOKEN_URL", "AUTH_AUDIENCE", "PRODUCT_INVENTORY_CLIENT_ID"} {
		if getEnv(k) == "" {
			return nil, fmt.Errorf("%s is required: Product Inventory only answers a bearer token", k)
		}
	}
	return &apiauth.ClientCredentials{
		TokenURL: getEnv("AUTH_TOKEN_URL"), Audience: getEnv("AUTH_AUDIENCE"), Scope: inventoryScope,
		ClientID: getEnv("PRODUCT_INVENTORY_CLIENT_ID"), ClientSecret: getEnv("PRODUCT_INVENTORY_CLIENT_SECRET"),
	}, nil
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
