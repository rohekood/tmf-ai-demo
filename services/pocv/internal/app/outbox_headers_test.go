package app_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/adapter/repository"
	"tmf/services/pocv/internal/app"
	"tmf/services/pocv/internal/usecase"

	amqp "github.com/rabbitmq/amqp091-go"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type stubCart struct{}

func (stubCart) GetCart(context.Context, string) (map[string]any, error) {
	return map[string]any{"items": []any{}}, nil
}

// TestOutbox_RelayedMessagesCarryUserAndNeverAuthorization drives the whole path with the real
// service wiring: a saga is started with a request context that holds the user, a correlation id
// and an Authorization bearer token; the outbox rows it writes are read back from Postgres; and
// the messages the running outbox worker relays through the real RabbitMQ publisher are consumed.
// Identity and correlation must arrive on the message; the token must be at neither place
// (docs/design/01 s.4.2, GAP-012).
func TestOutbox_RelayedMessagesCarryUserAndNeverAuthorization(t *testing.T) {
	pgConnStr := setupPGForApp(t)
	if pgConnStr == "" {
		return
	}
	amqpURL := rabbitURL(t)
	const token = "Bearer eyJ.secret.token"

	conn, err := amqp.Dial(amqpURL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	cfg := app.Config{DatabaseURL: pgConnStr, RabbitMQURL: amqpURL, Exchange: "ex.domain.order", QueueName: "q.pocv.saga.hdr"}
	if err := ch.ExchangeDeclare(cfg.Exchange, "topic", true, false, false, false, nil); err != nil {
		t.Fatal(err)
	}
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{rabbitmq.CmdInventoryResourceReserve, rabbitmq.EvtOrderSagaStatusChanged} {
		if err := ch.QueueBind(q.Name, key, cfg.Exchange, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	deliveries, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	if err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(runCtx, cfg) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("app.Run: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Error("app.Run did not stop")
		}
	}()

	sqlDB, err := sql.Open("postgres", pgConnStr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sqlDB.Close() }()
	latest := latestMigrationVersion(t)
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		var version int
		var dirty bool
		if err := sqlDB.QueryRow("SELECT version, dirty FROM schema_migrations").Scan(&version, &dirty); err == nil && version == latest && !dirty {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("schema was not migrated")
		}
	}

	db, err := gorm.Open(gormPostgres.Open(pgConnStr), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "auth0|alice")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-e2e")
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderAuthorization), token)
	ctx = context.WithValue(ctx, "authorization", token) //nolint:staticcheck // the string key the publisher also reads
	uc := usecase.NewSagaUseCase(repository.NewSagaRepository(db), repository.NewTransactionManager(db), stubCart{})
	if err := uc.StartSaga(ctx, "00000000-0000-0000-0000-0000000000c1", "00000000-0000-0000-0000-0000000000e2"); err != nil {
		t.Fatal(err)
	}

	var rows int
	if err := sqlDB.QueryRow(`SELECT count(*) FROM outbox_events WHERE headers->>'user' = 'auth0|alice'
		AND headers->>'X-User-ID' = 'auth0|alice' AND headers->>'X-Correlation-ID' = 'corr-e2e'`).Scan(&rows); err != nil || rows != 2 {
		t.Errorf("outbox rows holding user and correlation = %d (err %v), want 2", rows, err)
	}
	var leaked int
	if err := sqlDB.QueryRow(`SELECT count(*) FROM outbox_events WHERE headers ? 'Authorization' OR headers ? 'authorization'
		OR headers::text LIKE '%secret%' OR payload::text LIKE '%secret%'`).Scan(&leaked); err != nil || leaked != 0 {
		t.Errorf("outbox rows holding the Authorization or token = %d (err %v), want 0", leaked, err)
	}

	for want := 2; want > 0; want-- {
		select {
		case d := <-deliveries:
			if d.Headers["user"] != "auth0|alice" || d.Headers[rabbitmq.HeaderUserID] != "auth0|alice" {
				t.Errorf("%s headers = %v, want the user", d.RoutingKey, d.Headers)
			}
			if d.Headers[rabbitmq.HeaderCorrelationID] != "corr-e2e" {
				t.Errorf("%s headers = %v, want the correlation id", d.RoutingKey, d.Headers)
			}
			if _, ok := d.Headers[rabbitmq.HeaderAuthorization]; ok {
				t.Errorf("%s was relayed with an Authorization header", d.RoutingKey)
			}
			for _, v := range d.Headers {
				if s, _ := v.(string); strings.Contains(s, "secret") {
					t.Errorf("%s header leaks the token: %v", d.RoutingKey, d.Headers)
				}
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("%d relayed messages missing", want)
		}
	}
}
