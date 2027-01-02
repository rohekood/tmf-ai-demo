// Command server runs the Customer Engagement service: order and new-bill notifications (TMF681
// Communication Management, a log channel in the first slice) and loyalty points (TMF658 Loyalty
// Management), caused by Order Management's and Billing's events, with their read APIs and the
// probes on one port.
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
	"syscall"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	gormPostgres "gorm.io/driver/postgres"

	"tmf/pkg/apiauth"
	"tmf/pkg/dbpool/gormpool"
	"tmf/pkg/health"
	"tmf/pkg/httpport"
	"tmf/pkg/rabbitmq"
	"tmf/services/customer-engagement/internal/adapter/channel"
	"tmf/services/customer-engagement/internal/adapter/customer"
	"tmf/services/customer-engagement/internal/adapter/handler"
	"tmf/services/customer-engagement/internal/adapter/repository"
	"tmf/services/customer-engagement/internal/core/domain"
	"tmf/services/customer-engagement/internal/core/ports"
	"tmf/services/customer-engagement/internal/usecase"
)

const (
	// connectionName is the name the service's connection shows in the broker's management UI.
	connectionName = "tmf-customer-engagement"
	// orderExchange is the exchange Order Management publishes its events to, and engagementQueue
	// the queue bound to its created, completed, held, cancelled and reviewed events (scripts/rabbitmq/definitions.json).
	orderExchange   = "ex.domain.order"
	engagementQueue = "q.customer.engagement"
	// billingExchange is the exchange Billing and Invoicing publishes evt.bill.issued to (its
	// transactional outbox), and billQueue the queue bound to it. A queue is bound to one exchange
	// by its consumer, so the bill event has a queue of its own.
	billingExchange = "ex.domain.billing"
	billQueue       = "q.customer.engagement.bills"
	// workforceExchange is the exchange Appointment publishes evt.appointment.booked and
	// evt.workorder.completed to. The appointment queue is consumed only when appointmentQueueEnv
	// names it (unset: off), so an image rolled out before the queue is provisioned (the broker
	// is declared passively) does not fail on it. The provisioned name is
	// defaultAppointmentQueue (scripts/rabbitmq/definitions.json).
	workforceExchange       = "ex.domain.workforce"
	defaultAppointmentQueue = "q.customer.engagement.appointments"
	appointmentQueueEnv     = "ENGAGEMENT_APPOINTMENT_QUEUE"
	evtAppointmentBooked    = "evt.appointment.booked"
	evtWorkOrderCompleted   = "evt.workorder.completed"
)

// Seams for tests: the process exit, the migration run, the broker dial and consumer constructor,
// and the HTTP bind, so run's failure paths can be reached without breaking a live dependency and
// the port can be kernel-assigned.
var (
	exit       = os.Exit
	migrate    = repository.Migrate
	dialRabbit = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	// rabbitRetryDelay is the pause between attempts to re-establish the consumer's connection.
	rabbitRetryDelay = 2 * time.Second
	newConsumerFunc  = rabbitmq.NewConsumerWithConnection
	listen           = health.Listen
	// newRPCClient builds the Customer Management query client (its own broker connection: the
	// consumer's one is rebuilt on reconnect, the RPC client reconnects itself).
	newRPCClient = func(url string) (rpcClient, error) {
		c, err := rabbitmq.NewRPCClient(url, rabbitmq.WithConnectionName(connectionName+"-rpc"))
		if err != nil {
			return nil, err
		}
		return c, nil
	}
)

// rpcClient is what run needs from the RPC client.
type rpcClient interface {
	customer.Requester
	Close() error
}

// expirySweepInterval is how often points past their expiry are forfeited (only when
// LOYALTY_POINTS_EXPIRY_DAYS is set); a variable so a test can shorten it.
var expirySweepInterval = time.Hour

// startSweep is the expiry sweeper's entry point; a variable so a test can see whether run starts it.
var startSweep = sweepExpiry

// maxExpiryDays bounds LOYALTY_POINTS_EXPIRY_DAYS (ten years).
const maxExpiryDays = 3650

// maxPointValue bounds LOYALTY_POINT_VALUE (one point worth a thousand currency units is a typo).
const maxPointValue = 1000 * domain.MicroPerUnit

// rulesFromEnv reads the points rules, all owner-set (2026-12-26): LOYALTY_POINTS_EXPIRY_DAYS the
// days after which unspent points expire (default 0: never), LOYALTY_POINT_VALUE what one point is
// worth as a discount in the order's currency (a positive decimal of at most six places, default
// 0.01) and LOYALTY_REDEEM_MAX_SHARE the largest share of an order points may pay for (a decimal
// above 0 and up to 1 of at most four places, default 0.5). Which amount points are earned on is
// not configuration: it follows the customer's type (B2C gross, B2B net). The retired
// LOYALTY_POINTS_BASIS is refused rather than ignored, so a deployment still setting it fails
// loudly instead of earning on a basis it did not ask for.
func rulesFromEnv(getEnv func(string) string) (domain.Rules, error) {
	var r domain.Rules
	if getEnv("LOYALTY_POINTS_BASIS") != "" {
		return r, errors.New("LOYALTY_POINTS_BASIS is retired: points are earned on the gross amount for a B2C customer and on the net amount for a B2B one; remove it")
	}
	if raw := getEnv("LOYALTY_POINTS_EXPIRY_DAYS"); raw != "" {
		days, err := strconv.Atoi(raw)
		if err != nil || days < 0 || days > maxExpiryDays {
			return r, fmt.Errorf("LOYALTY_POINTS_EXPIRY_DAYS must be an integer from 0 to %d, got %q", maxExpiryDays, raw)
		}
		r.ExpiryDays = days
	}
	if raw := getEnv("LOYALTY_POINT_VALUE"); raw != "" {
		v, err := domain.ParseMicro(raw)
		if err != nil || v <= 0 || v > maxPointValue {
			return r, fmt.Errorf("LOYALTY_POINT_VALUE must be a decimal above 0 and up to 1000 with at most six decimals, got %q", raw)
		}
		r.PointValueMicro = v
	}
	if raw := getEnv("LOYALTY_REDEEM_MAX_SHARE"); raw != "" {
		v, err := domain.ParseMicro(raw)
		// Four decimals are whole basis points: the micro value must be a multiple of 100.
		if err != nil || v <= 0 || v > domain.MicroPerUnit || v%100 != 0 {
			return r, fmt.Errorf("LOYALTY_REDEEM_MAX_SHARE must be a decimal above 0 and up to 1 with at most four decimals, got %q", raw)
		}
		r.MaxShareBP = v / 100
	}
	return r, nil
}

// channelSettings is the notification channel chosen by the environment.
type channelSettings struct {
	messageType string
	email       channel.EmailConfig
}

// channelSettingsFromEnv reads NOTIFICATION_CHANNEL: log (the default) is the mock that writes ids
// to the log, smtp the e-mail channel (SMTP_ADDR, SMTP_FROM, SMTP_USERNAME, SMTP_PASSWORD from a
// Secret, SMTP_TLS). Anything else, or an incomplete smtp setting, stops the start.
func channelSettingsFromEnv(getEnv func(string) string) (channelSettings, error) {
	switch name := getEnv("NOTIFICATION_CHANNEL"); name {
	case "", domain.ChannelLog:
		return channelSettings{messageType: domain.ChannelLog}, nil
	case "smtp":
		cfg, err := channel.EmailConfigFromEnv(getEnv)
		return channelSettings{messageType: domain.ChannelEmail, email: cfg}, err
	default:
		return channelSettings{}, fmt.Errorf("NOTIFICATION_CHANNEL must be %q or %q, got %q", domain.ChannelLog, "smtp", name)
	}
}

// build returns the channel: the e-mail channel resolves the customer's address through contacts
// at send time.
func (c channelSettings) build(logger *slog.Logger, contacts ports.Contacts) ports.Channel {
	if c.messageType == domain.ChannelEmail {
		return channel.NewEmail(c.email, contacts, logger)
	}
	return channel.NewLog(logger)
}

// sweepExpiry forfeits expired points every interval until ctx ends. A failed sweep is logged and
// retried at the next tick: nothing is lost, the lots stay due.
func sweepExpiry(ctx context.Context, uc ports.Engagement, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			points, err := uc.ExpirePoints(ctx)
			if err != nil {
				slog.Error("loyalty points expiry sweep failed", "error", err)
			} else if points > 0 {
				slog.Info("loyalty points expired", "points", points)
			}
		}
	}
}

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

// run wires the service and blocks until ctx is cancelled. It returns an error instead of
// exiting so every startup failure path is testable. Configuration comes from the environment:
// DB_URL and RABBITMQ_URL (both required), AUTH_ISSUER_URL and AUTH_AUDIENCE (both required, see
// pkg/apiauth: a service without them does not start), HTTP_PORT (default 8080) and the DB_* pool settings of
// pkg/dbpool.
func run(ctx context.Context, getEnv func(string) string) error {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	dbURL := getEnv("DB_URL")
	if dbURL == "" {
		return errors.New("DB_URL environment variable is required")
	}
	rabbitURL := getEnv("RABBITMQ_URL")
	if rabbitURL == "" {
		return errors.New("RABBITMQ_URL environment variable is required")
	}
	// The REST API accepts only the tokens of the configured issuer and audience: without them the
	// service does not start, so it can never serve its API unauthenticated.
	authn, err := apiauth.FromEnv(getEnv)
	if err != nil {
		return err
	}
	// The port must be an integer in 1-65535: 0 would let the kernel pick a port nothing can
	// reach. Tests that need a kernel-assigned port rewrite the address in the listen seam.
	port, err := httpport.Resolve(getEnv("HTTP_PORT"), defaultPort)
	if err != nil {
		return err
	}

	rules, err := rulesFromEnv(getEnv)
	if err != nil {
		return err
	}

	chanSettings, err := channelSettingsFromEnv(getEnv)
	if err != nil {
		return err
	}

	db, err := gormpool.Open(gormPostgres.Open(dbURL), getEnv, repository.GormConfig())
	if err != nil {
		return fmt.Errorf("failed to connect to database: %w", err)
	}
	// DB() cannot fail for the postgres driver's *sql.DB pool.
	sqlDB, _ := db.DB()
	defer func() { _ = sqlDB.Close() }()

	if err := migrate(dbURL); err != nil {
		return err
	}
	slog.Info("database migrations applied successfully")

	rpc, err := newRPCClient(rabbitURL)
	if err != nil {
		return fmt.Errorf("failed to connect to RabbitMQ: %w", err)
	}
	defer func() { _ = rpc.Close() }()

	customers := customer.New(rpc)
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), chanSettings.build(logger, customers),
		customers, usecase.WithRules(rules), usecase.WithChannelType(chanSettings.messageType))
	events := handler.NewEvents(uc)
	appointmentQueue := getEnv(appointmentQueueEnv)

	// The consumer runs on the broker connection and dies with it: the supervisor builds it on the
	// first connection and rebuilds it on every reconnect.
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		c, err := newConsumerFunc(conn, orderExchange, engagementQueue, engagementConsumerOptions(events.HandleDeadLetter)...)
		if err != nil {
			return nil, fmt.Errorf("failed to create consumer %s: %w", engagementQueue, err)
		}
		for _, sub := range []struct {
			key string
			h   rabbitmq.ConsumerHandler
		}{
			{rabbitmq.EvtOrderManagementCreated, events.HandleOrderCreated},
			{rabbitmq.EvtOrderManagementCompleted, events.HandleOrderCompleted},
			{rabbitmq.EvtOrderManagementHeld, events.HandleOrderHeld},
			{rabbitmq.EvtOrderManagementCancelled, events.HandleOrderCancelled},
			{rabbitmq.EvtOrderManagementReviewed, events.HandleOrderReviewed},
		} {
			if err := c.Subscribe(sub.key, sub.h); err != nil {
				_ = c.Close()
				return nil, fmt.Errorf("failed to subscribe %s to %s: %w", engagementQueue, sub.key, err)
			}
		}
		bills, err := newConsumerFunc(conn, billingExchange, billQueue, rabbitmq.WithMessageTimeout(30*time.Second))
		if err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("failed to create consumer %s: %w", billQueue, err)
		}
		if err := bills.Subscribe(rabbitmq.EvtBillIssued, events.HandleBillIssued); err != nil {
			_ = bills.Close()
			_ = c.Close()
			return nil, fmt.Errorf("failed to subscribe %s to %s: %w", billQueue, rabbitmq.EvtBillIssued, err)
		}
		closeAll := func() { _ = bills.Close(); _ = c.Close() }
		if appointmentQueue == "" {
			return closeAll, nil
		}
		appts, err := newConsumerFunc(conn, workforceExchange, appointmentQueue, rabbitmq.WithMessageTimeout(usecase.ConsumerMessageTimeout))
		if err != nil {
			closeAll()
			return nil, fmt.Errorf("failed to create consumer %s: %w", appointmentQueue, err)
		}
		for _, sub := range []struct {
			key string
			h   rabbitmq.ConsumerHandler
		}{
			{evtAppointmentBooked, events.HandleAppointmentBooked},
			{evtWorkOrderCompleted, events.HandleWorkOrderCompleted},
		} {
			if err := appts.Subscribe(sub.key, sub.h); err != nil {
				_ = appts.Close()
				closeAll()
				return nil, fmt.Errorf("failed to subscribe %s to %s: %w", appointmentQueue, sub.key, err)
			}
		}
		return func() { _ = appts.Close(); closeAll() }, nil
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

	// Unspent points expire only when the owner configured an expiry period.
	if rules.ExpiryDays > 0 {
		sweepDone := make(chan struct{})
		sweepCtx, stopSweep := context.WithCancel(ctx)
		go func() { defer close(sweepDone); startSweep(sweepCtx, uc, expirySweepInterval) }()
		defer func() { stopSweep(); <-sweepDone }()
	}

	// One HTTP server on one mux: the probes (/healthz is liveness, /readyz and /health report the
	// database, the broker connection and the consumer) are the only open paths; every other path,
	// the read APIs under /tmf-api/ and an unknown one alike, is behind the token check (a 401
	// without a valid token, so an unknown path is not a map of the API).
	mux := http.NewServeMux()
	handler.NewREST(uc, authn).Register(mux)
	probes := health.New(sqlDB.PingContext, sup.Conn).WithConsumers(sup.ConsumersHealthy).Handler()
	for _, p := range []string{"GET /healthz", "GET /readyz", "GET /health"} {
		mux.Handle(p, probes)
	}
	srv, err := listen(":"+port, handler.Middleware(mux, logger))
	if err != nil {
		return fmt.Errorf("failed to start http server: %w", err)
	}
	defer srv.Close()

	slog.Info("Customer Engagement Service Started", "addr", srv.Addr())
	<-ctx.Done()
	slog.Info("Shutting down...")
	return nil
}

// engagementConsumerOptions are the options of the q.customer.engagement consumer: a message
// timeout and the dead-letter hook, and deliberately no WithMaxRetries / WithRetryBackoff, so the
// consumer retries with the pkg/rabbitmq defaults. customer.BreakerCooldown is derived from
// exactly those defaults (see its comment): TestEngagementConsumerOptions_KeepTheRetryDefaults
// fails when a retry setting changes, so whoever tunes the retries revisits the cool-down.
func engagementConsumerOptions(hook rabbitmq.DeadLetterHook) []rabbitmq.ConsumerOption {
	return []rabbitmq.ConsumerOption{
		rabbitmq.WithMessageTimeout(usecase.ConsumerMessageTimeout),
		rabbitmq.WithDeadLetterHook(hook),
	}
}
