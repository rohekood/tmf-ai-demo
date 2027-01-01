// Command server runs the Geographic Address service: the TMF673 address validation and
// retrieval and the TMF645 technical feasibility check as a REST API, and the GIS geography
// query qualification sends over RabbitMQ. The valid addresses are kept in a PostgreSQL register
// (the address ids are random keys of it), and the validations and checks the API answers are
// stored too, so they have hrefs; the zone and technology of a street come from its
// gazetteer, loaded by the operator (scripts/seed/seed-gazetteer.sh).
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres" // the postgres migration driver
	_ "github.com/golang-migrate/migrate/v4/source/file"       // the file migration source
	amqp "github.com/rabbitmq/amqp091-go"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"tmf/pkg/dbpool/gormpool"
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/rabbitmq"
	"tmf/services/geo-address/internal/adapter/gis"
	"tmf/services/geo-address/internal/adapter/handler"
	"tmf/services/geo-address/internal/adapter/peerguard"
	"tmf/services/geo-address/internal/adapter/repository"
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

// The RPC queue drops a query nobody took within rpcQueueTTL: the only caller, qualification, gives
// up after 10 s (check_eligibility), so an older query is answered to nobody. Without the bound,
// while the service is down (the peer guard restart loop next to mock-gis, a deploy, an outage) the
// queue collects every query.gis.geography.check and the replicas answer the stale ones in a burst
// when they return. 15 s is the caller's 10 s plus slack for a slow consumer. The 10 s is the
// context timeout in services/qualification/internal/usecase/check_eligibility.go; the TTL must
// stay above it, or a query the caller still waits for is expired and dead-lettered (a spurious
// timeout), and no constant ties the two together: change one, check the other. Expired queries are
// dead-lettered, so the dead-letter queue keeps only the newest rpcDLQMaxLength. Both are queue
// arguments the broker definitions must carry too (the topology test compares them); changing them
// on an existing queue needs the queue deleted and recreated (docs/ARCHITECTURE.md).
const (
	rpcQueueTTL     = 15 * time.Second
	rpcDLQMaxLength = 1000
)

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
	// listenOperator binds the operator API, on the loopback interface; tests wrap it too.
	listenOperator = health.Listen
	// now is the clock of the API resources.
	now = time.Now
	// runPrune runs the register's retention job; tests replace it.
	runPrune = func(ctx context.Context, job *usecase.PruneRegister, interval time.Duration) {
		job.RunEvery(ctx, interval)
	}
)

// defaultPort is the HTTP port unless HTTP_PORT says otherwise; a variable so tests can point it
// at their sentinel port.
var defaultPort = "8080"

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
// (default empty: no city is excluded, the gazetteer decides), DB_URL (required) and the DB_*
// pool settings, GEO_GIS_PROVIDER (default "standin", the only provider there is) with APP_ENV
// and GEO_GIS_ALLOW_STANDIN (see checkGISProvider), GEO_GAZETTEER_STRICT (default true: an
// address the gazetteer has no street for is out of the footprint; false is the opt-in lenient
// mode where a served address without a street gets the default zone and technology),
// GEO_SPEC_TECHNOLOGIES, which service specification needs which access technology
// ("CFS_HSI=GPON,FTTH;CFS_DSL=VDSL"; default empty: a specification has no requirement), and
// GEO_ADDRESS_ID_KEY, the secret (at least 16 bytes) the sealed address ids of the service's
// first version were issued under. It is optional: with it those ids keep resolving (they are
// registered on first read), without it they are unknown; no new id is sealed any more.
// GEO_ADDRESS_RETENTION_DAYS (default 365, 7 to 3650) is how long a registered address is kept
// after it was last validated or read, and GEO_ADDRESS_PRUNE_INTERVAL (default 1h, at least 1m)
// how often the job that deletes the expired ones runs (retention.go). GEO_ADDRESS_OPERATOR_PORT
// (default empty: off) opens the operator API that erases one address by id (operator.go).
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
	legacy, err := newLegacyCodec(getEnv("GEO_ADDRESS_ID_KEY"))
	if err != nil {
		return err
	}
	strict, err := parseStrict(getEnv("GEO_GAZETTEER_STRICT"))
	if err != nil {
		return err
	}
	specs, err := domain.ParseSpecTechnologies(getEnv("GEO_SPEC_TECHNOLOGIES"))
	if err != nil {
		return err
	}
	if err := checkGISProvider(getEnv); err != nil {
		return err
	}
	retention, err := readRetentionConfig(getEnv)
	if err != nil {
		return err
	}
	operatorPort, err := readOperatorPort(getEnv)
	if err != nil {
		return err
	}
	dbURL := getEnv("DB_URL")
	if dbURL == "" {
		return errors.New("DB_URL environment variable is required")
	}

	db, err := openDB(dbURL, getEnv)
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}
	// Close the pool when run returns, so repeated runs in one process (tests) do not exhaust
	// the database's connection limit. DB() cannot fail for the postgres driver's *sql.DB pool.
	sqlDB, _ := db.DB()
	defer func() { _ = sqlDB.Close() }()
	if err := migrateUp(dbURL); err != nil {
		return err
	}
	// The only GIS adapter there is, the stand-in over the footprint and the gazetteer table;
	// checkGISProvider has refused every configuration that asks for anything else.
	provider := gis.NewStandIn(domain.NewFootprint(strings.Split(unserved, ",")), repository.NewGazetteer(db), strict)
	register := repository.NewRegister(db, repository.WithRetention(retention.period))
	records := repository.NewRecords(db, repository.WithRecordsRetention(retention.period))
	svc := usecase.New(provider, register, records, legacy,
		usecase.WithSpecTechnologies(specs))

	pub, err := newPublisher(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to create publisher: %w", err)
	}
	defer func() { _ = pub.Close() }()

	rpc := handler.NewRPC(svc, pub, logger)
	// The consumer runs on the broker connection and dies with it; the supervisor builds it on
	// the first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, marketExchange, rpcQueue,
			rabbitmq.WithMessageTimeout(30*time.Second),
			rabbitmq.WithQueueMessageTTL(rpcQueueTTL), rabbitmq.WithDeadLetterQueueMaxLength(rpcDLQMaxLength))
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

	// One HTTP server: the REST API and the probes. Readiness is the database, the broker
	// connection and the consumer.
	mux := http.NewServeMux()
	handler.NewHTTP(svc, now).Register(mux)
	probes := health.New(sqlDB.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler()
	for _, p := range []string{"GET /healthz", "GET /readyz", "GET /health"} {
		mux.Handle(p, probes)
	}
	srv, err := listen(":"+port, mux)
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer srv.Close()

	// The operator API: its own listener on the loopback interface, never on the public mux.
	if operatorPort != "" {
		opMux := http.NewServeMux()
		handler.NewOperator(usecase.NewEraseAddress(repository.NewEraser(db), logger)).Register(opMux)
		opSrv, err := listenOperator("127.0.0.1:"+operatorPort, opMux)
		if err != nil {
			return fmt.Errorf("failed to start operator http server: %w", err)
		}
		defer opSrv.Close()
	}

	// The retention job (the address register, the stored validations and checks) runs until shutdown; the service waits for it to
	// stop before it returns.
	jobCtx, stopJob := context.WithCancel(ctx)
	jobDone := make(chan struct{})
	go func() {
		defer close(jobDone)
		runPrune(jobCtx, usecase.NewPruneRegister(register, logger).Also("validations and checks", records), retention.interval)
	}()
	defer func() { stopJob(); <-jobDone }()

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

// openDB opens the pool of the register. GORM's own logger is off: it logs a failed statement
// with its parameters inlined, which here are the street and city of a person's address. A
// database error reaches the HTTP adapter's JSON log through the returned error, which carries
// no parameter values. (The migration runner has no logger set and logs nothing of its own.)
func openDB(dbURL string, getEnv func(string) string) (*gorm.DB, error) {
	return gormpool.Open(gormPostgres.Open(dbURL), getEnv, &gorm.Config{Logger: logger.Discard})
}

// migrateUp applies the schema migrations (docs/architecture/POSTGRES_STANDARDS.md s.1); the
// files are read from the working directory, where the image puts them.
func migrateUp(dbURL string) error {
	m, err := migrate.New("file://internal/infrastructure/postgres/migrations", dbURL)
	if err != nil {
		return fmt.Errorf("failed to initialize migrations: %w", err)
	}
	defer func() { _, _ = m.Close() }()
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return fmt.Errorf("failed to run migrations: %w", err)
	}
	slog.Info("database migrations applied successfully")
	return nil
}

// parseStrict reads GEO_GAZETTEER_STRICT: unset or empty is true (a street the gazetteer does
// not list is not served); false is the opt-in lenient mode.
func parseStrict(v string) (bool, error) {
	if v == "" {
		return true, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("GEO_GAZETTEER_STRICT must be true or false, got %q", v)
	}
	return b, nil
}

// newLegacyCodec builds the codec that opens the sealed ids of the service's first version from
// the configured secret; without one there is none and those ids are unknown.
func newLegacyCodec(key string) (*domain.IDCodec, error) {
	if key == "" {
		slog.Warn("GEO_ADDRESS_ID_KEY is not set: sealed address ids issued by the first version of the service will answer 404 (not found); new ids are unaffected")
		return nil, nil
	}
	c, err := domain.NewIDCodec([]byte(key))
	if err != nil {
		return nil, err
	}
	return &c, nil
}
