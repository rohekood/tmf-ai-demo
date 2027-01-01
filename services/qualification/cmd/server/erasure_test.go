package main

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/pkg/rabbitmq/topologytest"
)

const erasureQueueName = "q.qualification.customer.erasure"

// With the erasure consumer on, the service consumes evt.customer.deleted from its own durable
// queue, which is provisioned (with its dead-letter chain) in scripts/rabbitmq/definitions.json,
// and the confirmation it relays reaches Customer Management's completion ledger.
func TestRun_ErasureConsumerMatchesDefinitions(t *testing.T) {
	f := &fakes{}
	f.install(t)
	var rec topologytest.Recorder
	newConsumerFunc = rec.NewConsumerWithConnection

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, env(map[string]string{
			"POSTGRES_URL": newDB(t), "REDIS_ADDR": "127.0.0.1:1", "APP_ENV": "test", erasureQueueEnv: erasureQueueName,
		}))
	}()

	require.True(t, rec.Await(3, 60*time.Second), "consumers recorded: %v", rec.Queues())
	cancel()
	require.NoError(t, <-done)

	topologytest.AssertConsumes(t, &rec, "q.qual.command", "q.qual.rpc", erasureQueueName)
	assert.Contains(t, topologytest.Routes(t, "customer.events", "evt.customer.deleted"), erasureQueueName)
	assert.Equal(t, []string{"q.customer.management.erasure.confirmations"}, topologytest.Routes(t, erasure.ConfirmationExchange, erasure.ConfirmationRoutingKey))
	topologytest.AssertDefinitions(t, erasureQueueName)
	assert.Equal(t, "customer.events", erasureExchange)
	assert.Equal(t, "evt.customer.deleted", evtCustomerDeleted)
}

// The erasure consumer is the kit's handler over the real eraser: a delivery erases the customer's
// sessions, a malformed body is dead-lettered without retries.
func TestRun_ErasureConsumerErasesAndRejectsAMalformedBody(t *testing.T) {
	f := &fakes{}
	f.install(t)
	dbURL := newDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, env(map[string]string{
			"POSTGRES_URL": dbURL, "REDIS_ADDR": "127.0.0.1:1", "APP_ENV": "test", erasureQueueEnv: erasureQueueName,
		}))
	}()
	handler := func() rabbitmq.ConsumerHandler {
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			f.mu.Lock()
			if len(f.consumers) == 3 && f.consumers[2].subscribed.Load() > 0 {
				c := f.consumers[2]
				f.mu.Unlock()
				assert.Equal(t, "evt.customer.deleted", c.key)
				return c.handler
			}
			f.mu.Unlock()
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("the erasure consumer never subscribed")
		return nil
	}()

	db, err := sql.Open("postgres", dbURL)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	customer := uuid.NewString()
	_, err = db.Exec(`INSERT INTO qualification_sessions (id, customer_id, address, qualified_offers, status) VALUES ($1, $2, '{"street":"Secret"}', '[]', 'Qualified')`, uuid.NewString(), customer)
	require.NoError(t, err)

	require.NoError(t, handler(context.Background(), []byte(`{"id":"`+customer+`"}`)))
	var n int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM qualification_sessions WHERE customer_id = $1`, customer).Scan(&n))
	assert.Zero(t, n)
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM outbox_events WHERE routing_key = $1`, erasure.ConfirmationRoutingKey).Scan(&n))
	assert.Equal(t, 1, n)

	err = handler(context.Background(), []byte(`{"id": 7}`))
	require.Error(t, err)
	assert.True(t, rabbitmq.IsPermanent(err))

	// The command path checks the ledger: a late command of the erased customer stores no session,
	// one of a live customer does, and a command whose acting user is the erased customer is
	// audited as the system.
	command := f.commandHandler(t)
	send := func(ctx context.Context, customerID string) string {
		session := uuid.NewString()
		body := `{"sessionId":"` + session + `","customerId":"` + customerID + `","address":{"street":"Secret","city":"Tallinn"},"correlationId":"c-` + session + `"}`
		require.NoError(t, command(ctx, []byte(body)))
		return session
	}
	stored := func(session string) int {
		require.NoError(t, db.QueryRow(`SELECT count(*) FROM qualification_sessions WHERE id = $1`, session).Scan(&n))
		return n
	}
	assert.Zero(t, stored(send(context.Background(), customer)), "a late command of an erased customer stores nothing")
	assert.Equal(t, 1, stored(send(context.Background(), uuid.NewString())), "a live customer's command is stored")
	asErased := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, customer)
	session := send(asErased, "")
	require.Equal(t, 1, stored(session))
	var user string
	require.NoError(t, db.QueryRow(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'qualification_sessions' AND new_data->>'id' = $1`, session).Scan(&user))
	assert.Equal(t, "system.qualification", user)

	cancel()
	require.NoError(t, <-done)
}

// commandHandler waits for the command consumer's subscription and returns its handler.
func (f *fakes) commandHandler(t *testing.T) rabbitmq.ConsumerHandler {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		if len(f.consumers) > 0 && f.consumers[0].subscribed.Load() > 0 {
			h := f.consumers[0].handler
			f.mu.Unlock()
			return h
		}
		f.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the command consumer never subscribed")
	return nil
}

// Off by default: without the queue variable only the two service consumers exist and no key is
// demanded.
func TestRun_ErasureConsumerIsOffWithoutItsQueue(t *testing.T) {
	f := &fakes{}
	f.install(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cancelAfterReady(cancel, f)

	require.NoError(t, run(ctx, env(map[string]string{"POSTGRES_URL": newDB(t), "REDIS_ADDR": "127.0.0.1:1"})))

	f.mu.Lock()
	defer f.mu.Unlock()
	assert.Len(t, f.consumers, 2)
}
