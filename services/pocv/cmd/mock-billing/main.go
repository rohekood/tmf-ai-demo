package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"tmf/pkg/rabbitmq"
)

const (
	defaultRabbitMQURL = "amqp://guest:guest@localhost:5672/"
	orderExchange      = "ex.domain.order"
	billingQueue       = "q.mock.billing"
	// declineThreshold is the amount above which a payment is declined.
	declineThreshold = 1000
)

// Connection names the broker UI lists, so the service's connections can be told apart.
const (
	connectionName          = "tmf-mock-billing"
	publisherConnectionName = "tmf-mock-billing-publisher"
)

// Seams for tests: the process exit and the RabbitMQ constructors.
var (
	osExit     = os.Exit
	dialRabbit = func(url string) (*amqp.Connection, error) { return rabbitmq.DialNamed(url, connectionName) }
	// rabbitRetryDelay is the pause between attempts to re-establish the consumer's connection.
	rabbitRetryDelay = 2 * time.Second
	newConsumerFunc  = rabbitmq.NewConsumerWithConnection
	newPublisher     = func(url string) (rabbitmq.Publisher, error) {
		return rabbitmq.NewNamedPublisher(url, publisherConnectionName)
	}
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	url := os.Getenv("RABBITMQ_URL")
	if url == "" {
		url = defaultRabbitMQURL
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	err := run(ctx, url, logger)
	stop()
	if err != nil {
		logger.Error("Mock Billing failed", "error", err)
		osExit(1)
	}
}

// run consumes payment authorize and void commands and answers with an authorized or declined
// event, or a voided event, until ctx is cancelled. Resources are always closed on return.
func run(ctx context.Context, url string, logger *slog.Logger) error {
	publisher, err := newPublisher(url)
	if err != nil {
		return fmt.Errorf("create publisher: %w", err)
	}
	defer func() {
		if err := publisher.Close(); err != nil {
			logger.Error("Failed to close publisher", "error", err)
		}
	}()
	if err := publisher.DeclareTopicExchange(orderExchange, true, false, false, false); err != nil {
		return fmt.Errorf("declare exchange: %w", err)
	}

	// The consumer runs on the broker connection and dies with it: the shared consumer's
	// delivery loop ends silently and never resubscribes (the publisher redials by itself). The
	// supervisor builds the consumer on the first connection and rebuilds it on every reconnect.
	ledger := newLedger()
	setup := func(_ context.Context, conn *amqp.Connection, _ func(error)) (func(), error) {
		consumer, err := newConsumerFunc(conn, orderExchange, billingQueue)
		if err != nil {
			return nil, fmt.Errorf("create consumer: %w", err)
		}
		stop := func() {
			if err := consumer.Close(); err != nil {
				logger.Error("Failed to close consumer", "error", err)
			}
		}
		for topic, handler := range map[string]rabbitmq.ConsumerHandler{
			rabbitmq.CmdPaymentTransactionAuthorize: paymentHandler(publisher, logger, ledger),
			rabbitmq.CmdPaymentVoid:                 voidHandler(publisher, logger, ledger),
		} {
			if err := consumer.Subscribe(topic, handler); err != nil {
				stop()
				return nil, fmt.Errorf("subscribe %s: %w", topic, err)
			}
		}
		return stop, nil
	}
	conn, err := dialRabbit(url)
	if err != nil {
		return fmt.Errorf("connect to RabbitMQ: %w", err)
	}
	sup, err := rabbitmq.Supervise(conn, func() (*amqp.Connection, error) { return dialRabbit(url) }, setup,
		rabbitmq.WithSuperviseRetryDelay(rabbitRetryDelay))
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer func() { _ = sup.Close() }()

	logger.Info("Mock Billing Started")
	<-ctx.Done()
	return nil
}

// Results of a void, reported in evt.payment.voided (docs/interfaces/billing.json).
const (
	voidResultVoided        = "voided"         // the authorisation existed and is now void
	voidResultAlreadyVoided = "already_voided" // a redelivered void: nothing changes, the answer is repeated
	voidResultNotAuthorized = "not_authorized" // no authorisation is known for the saga: nothing to void
)

// ledger remembers which sagas this process authorised and which authorisations it voided, so a
// void is idempotent: voiding twice is answered twice with the same outcome and changes nothing
// the second time. It is in memory (this is a stand-in provider): an authorisation made before a
// restart is no longer known and a void for it is answered not_authorized. A real provider
// persists this.
type ledger struct {
	mu     sync.Mutex
	voided map[string]bool // sagaId -> voided? (present: authorised)
}

func newLedger() *ledger { return &ledger{voided: map[string]bool{}} }

// authorize records an authorisation. A repeated authorize for a voided saga leaves it voided.
func (l *ledger) authorize(sagaID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, known := l.voided[sagaID]; !known {
		l.voided[sagaID] = false
	}
}

// void voids the saga's authorisation and reports the outcome.
func (l *ledger) void(sagaID string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	voided, known := l.voided[sagaID]
	switch {
	case !known:
		return voidResultNotAuthorized
	case voided:
		return voidResultAlreadyVoided
	}
	l.voided[sagaID] = true
	return voidResultVoided
}

// amount is the {value,currency} object of docs/interfaces/billing.json. A bare JSON number (the
// shape pocv sent before the contract was honoured, possibly still in an outbox row or queue) is
// accepted as a value without a currency. Value is a pointer so a missing amount (null or absent)
// is told apart from a legal zero (a free cart).
type amount struct {
	Value    *float64 `json:"value"`
	Currency string   `json:"currency"`
}

func (a *amount) UnmarshalJSON(b []byte) error {
	if string(b) == "null" { // a bare null is a missing amount, not 0
		*a = amount{}
		return nil
	}
	var v float64
	if err := json.Unmarshal(b, &v); err == nil {
		*a = amount{Value: &v}
		return nil
	}
	type plain amount
	return json.Unmarshal(b, (*plain)(a))
}

// paymentHandler decides the payment outcome: a missing (null or absent) or negative amount (InvalidAmount)
// and amounts above declineThreshold are declined, everything else is authorized (and recorded in the ledger).
func paymentHandler(publisher rabbitmq.Publisher, logger *slog.Logger, l *ledger) rabbitmq.ConsumerHandler {
	return func(ctx context.Context, payload []byte) error {
		var cmd struct {
			SagaID string `json:"sagaId"`
			Amount amount `json:"amount"`
		}
		if err := json.Unmarshal(payload, &cmd); err != nil {
			return err
		}

		// The reply carries what docs/interfaces/billing.json lists: a transactionId when
		// authorized (one authorisation per saga, so it is derived from the sagaId and stable
		// across redeliveries), a reason when declined.
		topic := rabbitmq.EvtPaymentTransactionAuthorized
		reply := map[string]string{"sagaId": cmd.SagaID}
		switch {
		case cmd.Amount.Value == nil || *cmd.Amount.Value < 0:
			// A missing (null, absent) or negative amount is never authorised silently. Zero is
			// legal: a free offering gives a free cart.
			topic = rabbitmq.EvtPaymentTransactionDeclined
			reply["reason"] = "InvalidAmount"
		case *cmd.Amount.Value > declineThreshold:
			topic = rabbitmq.EvtPaymentTransactionDeclined
			reply["reason"] = "AmountAboveThreshold"
		default:
			l.authorize(cmd.SagaID)
			reply["transactionId"] = "txn-" + cmd.SagaID
		}

		logger.Info("Processing Payment", "sagaId", cmd.SagaID, "amount", cmd.Amount.Value, "currency", cmd.Amount.Currency, "outcome", topic)

		return publisher.Publish(ctx, orderExchange, topic, reply)
	}
}

// voidHandler voids the authorisation of a saga (compensation for a payment authorised after the
// saga timed out) and always answers evt.payment.voided with the outcome, also for a repeated
// void or a saga with nothing authorised, so the compensation is idempotent and observable.
func voidHandler(publisher rabbitmq.Publisher, logger *slog.Logger, l *ledger) rabbitmq.ConsumerHandler {
	return func(ctx context.Context, payload []byte) error {
		var cmd struct {
			SagaID string `json:"sagaId"`
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(payload, &cmd); err != nil {
			return err
		}

		result := l.void(cmd.SagaID)
		logger.Info("Voiding Payment", "sagaId", cmd.SagaID, "reason", cmd.Reason, "result", result)

		return publisher.Publish(ctx, orderExchange, rabbitmq.EvtPaymentVoided,
			map[string]string{"sagaId": cmd.SagaID, "result": result})
	}
}
