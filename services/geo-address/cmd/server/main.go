// Command server runs the Geographic Address service: the TMF673 address validation and
// retrieval and the TMF645 technical feasibility check as a REST API, and the GIS geography
// query qualification sends over RabbitMQ. The service is stateless: it owns no database.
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
	"strings"
	"syscall"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/rabbitmq"
	"tmf/services/geo-address/internal/adapter/handler"
	"tmf/services/geo-address/internal/adapter/peerguard"
	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/usecase"
)

// Connection names the broker UI lists, so the service's connections can be told apart.
const (
	connectionName          = "tmf-geo-address"
	publisherConnectionName = "tmf-geo-address-publisher"
)

// The exchange and queue of the geography query (provisioned in scripts/rabbitmq/definitions.json).
// mock-gis answers the same query on its own queue; run one of the two, not both: the service
// refuses to run while mock-gis consumes peerQueue (see peerguard).
const (
	marketExchange = "ex.domain.market"
	rpcQueue       = "q.geo.address.rpc"
	peerQueue      = "q.mock.gis.rpc"
)

// defaultUnservedCities is what GEO_UNSERVED_CITIES defaults to: the city mock-gis refuses, so
// both providers give the demo the same answers.
const defaultUnservedCities = "Nowhere"

// Seams for tests: the process exit and the RabbitMQ constructors.
var (
	exit       = os.Exit
	dialRabbit = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	// rabbitRetryDelay is the pause between attempts to re-establish the consumer's connection.
	rabbitRetryDelay = 2 * time.Second
	newPublisher     = func(url string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
	}
	newConsumerFunc = rabbitmq.NewConsumerWithConnection
	// peerCheckInterval is how often the service looks for another GIS provider after startup.
	peerCheckInterval = 5 * time.Second
	// listen binds the HTTP server; tests wrap it to learn the port the kernel assigned.
	listen = health.Listen
	// now and newID are the clock and the id source of the API resources.
	now   = time.Now
	newID = randomID
)

// defaultPort is the HTTP port unless HTTP_PORT says otherwise; a variable so tests can point it
// at their sentinel port.
var defaultPort = "8080"

// randomID is a 128-bit random hex id for the validation and check resources.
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

// run wires the service and blocks until ctx is cancelled. Configuration: RABBITMQ_URL, HTTP_PORT
// (default 8080), GEO_UNSERVED_CITIES, a comma-separated list of cities outside the footprint
// (default "Nowhere", the city mock-gis refuses), and GEO_ADDRESS_ID_KEY, the secret (at least
// 16 bytes) the address ids are sealed with. Without a key the service makes one up at every
// start: ids then do not outlive the process and are not shared by replicas.
func run(ctx context.Context, getEnv func(string) string) error {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	rabbitURL := getEnv("RABBITMQ_URL")
	if rabbitURL == "" {
		rabbitURL = "amqp://guest:guest@localhost:5672/"
	}
	// The port must be an integer in 1-65535: 0 would let the kernel pick a port nothing can
	// reach. Tests that need a kernel-assigned port rewrite the address in the listen seam.
	port, err := httpport.Resolve(getEnv("HTTP_PORT"), defaultPort)
	if err != nil {
		return err
	}
	unserved := getEnv("GEO_UNSERVED_CITIES")
	if unserved == "" {
		unserved = defaultUnservedCities
	}
	ids, err := newIDCodec(getEnv("GEO_ADDRESS_ID_KEY"), logger)
	if err != nil {
		return err
	}
	svc := usecase.New(domain.NewFootprint(strings.Split(unserved, ",")), ids)

	pub, err := newPublisher(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() { _ = pub.Close() }()

	rpc := handler.NewRPC(svc, pub, logger)
	// The consumer runs on the broker connection and dies with it; the supervisor builds it on
	// the first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, marketExchange, rpcQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer %s: %w", rpcQueue, err)
		}
		if err := rpc.Bind(c); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s: %w", rpcQueue, err)
		}
		return func() { _ = c.Close() }, nil
	}
	conn, err := dialRabbit(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to connect to RabbitMQ: %w", err)
	}
	sup, err := rabbitmq.Supervise(conn, func() (*amqp.Connection, error) { return dialRabbit(rabbitURL) }, setup,
		rabbitmq.WithSuperviseRetryDelay(rabbitRetryDelay))
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer func() { _ = sup.Close() }()

	// Another GIS provider on the same query would answer it too, and the first reply wins: refuse
	// to run next to one, now and whenever it shows up later.
	if err := peerguard.Check(sup.Conn(), peerQueue); err != nil {
		return err
	}
	guardCtx, stopGuard := context.WithCancel(ctx)
	defer stopGuard()
	peerFound := make(chan error, 1)
	go peerguard.Watch(guardCtx, sup.Conn, peerQueue, peerCheckInterval, func(err error) { peerFound <- err; stopGuard() })

	// One HTTP server: the REST API and the probes. The service has no database, so readiness
	// is the broker connection and the consumer.
	mux := http.NewServeMux()
	handler.NewHTTP(svc, now, newID).Register(mux)
	probes := health.New(func(context.Context) error { return nil }, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler()
	for _, p := range []string{"GET /healthz", "GET /readyz", "GET /health"} {
		mux.Handle(p, probes)
	}
	srv, err := listen(":"+port, mux)
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer srv.Close()

	slog.Info("Geographic Address Service Started", "addr", srv.Addr())
	<-guardCtx.Done()
	select {
	case err := <-peerFound:
		return err
	default:
	}
	slog.Info("Shutting down...")
	return nil
}

// newIDCodec builds the address id codec from the configured secret, or from a random one when
// none is configured.
func newIDCodec(key string, logger *slog.Logger) (domain.IDCodec, error) {
	if key != "" {
		return domain.NewIDCodec([]byte(key))
	}
	logger.Warn("GEO_ADDRESS_ID_KEY is not set: address ids are valid only for this process")
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails on supported platforms
	return domain.NewIDCodec(b)
}
