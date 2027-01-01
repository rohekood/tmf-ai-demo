package worker

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/adapter/repository"
)

// The confirmation of an erase goes to privacy.events, published with a context that holds no values
// at all: the broker layer copies the user and the bearer token from the context into the headers,
// and the confirmation of a customer's erasure must carry none of them. Every other event goes to
// the service's own exchange with the identity stored on its row.
func TestOutboxWorker_TheErasureConfirmationGoesToPrivacyEventsWithoutAnIdentity(t *testing.T) {
	db := setupTestDB(t)
	now := time.Now()
	for _, e := range []repository.OutboxEventModel{
		{ID: uuid.New(), Topic: erasure.ConfirmationRoutingKey, Payload: []byte(`{"service":"pocv"}`), Status: repository.StatusPending, CreatedAt: now},
		{ID: uuid.New(), Topic: "evt.other", Payload: []byte(`{}`), Headers: []byte(`{"X-User-ID":"u1"}`), Status: repository.StatusPending, CreatedAt: now.Add(time.Millisecond)},
	} {
		if err := db.Create(&e).Error; err != nil {
			t.Fatal(err)
		}
	}
	type seen struct {
		exchange string
		user     any
		bearer   any
	}
	got := map[string]seen{}
	pub := &mockPublisher{publish: func(ctx context.Context, exchange, key string, _ any) error {
		got[key] = seen{exchange, ctx.Value(rabbitmq.Key(rabbitmq.HeaderUserID)), ctx.Value(rabbitmq.Key(rabbitmq.HeaderAuthorization))}
		return nil
	}}
	ctx := context.WithValue(context.Background(), rabbitmq.Key(rabbitmq.HeaderUserID), "relay-user")
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderAuthorization), "Bearer secret")

	NewOutboxWorker(db, pub, "ex.domain.order").processBatch(ctx)

	if c := got[erasure.ConfirmationRoutingKey]; c.exchange != erasure.ConfirmationExchange || c.user != nil || c.bearer != nil {
		t.Errorf("confirmation published as %+v, want privacy.events with no identity", c)
	}
	if o := got["evt.other"]; o.exchange != "ex.domain.order" || o.user != "u1" {
		t.Errorf("other event published as %+v, want the service exchange and the stored user", o)
	}
}

// A shutdown while the confirmation is being published cancels the bare context it is published with.
func TestOutboxWorker_AShutdownCancelsThePublishOfTheConfirmation(t *testing.T) {
	db := setupTestDB(t)
	if err := db.Create(&repository.OutboxEventModel{ID: uuid.New(), Topic: erasure.ConfirmationRoutingKey, Payload: []byte(`{}`), Status: repository.StatusPending, CreatedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancelled := make(chan bool, 1)
	pub := &mockPublisher{publish: func(pc context.Context, _, _ string, _ any) error {
		cancel()
		select {
		case <-pc.Done():
			cancelled <- true
		case <-time.After(5 * time.Second):
			cancelled <- false
		}
		return pc.Err()
	}}

	NewOutboxWorker(db, pub, "ex").processBatch(ctx)

	if !<-cancelled {
		t.Fatal("the shutdown did not reach the publish of the confirmation")
	}
}
