package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	prabbit "tmf/pkg/rabbitmq"
)

func TestReadRetentionConfig(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	cfg, err := readRetentionConfig(env(nil))
	require.NoError(t, err)
	assert.Equal(t, 24, cfg.months, "the recommended 24 months")
	assert.Equal(t, time.Hour, cfg.interval)

	cfg, err = readRetentionConfig(env(map[string]string{"CREDIT_RESTRICTED_RETENTION_MONTHS": " 12 ", "CREDIT_RETENTION_INTERVAL": "30m"}))
	require.NoError(t, err)
	assert.Equal(t, 12, cfg.months)
	assert.Equal(t, 30*time.Minute, cfg.interval)

	for _, bad := range []map[string]string{
		{"CREDIT_RESTRICTED_RETENTION_MONTHS": "0"},
		{"CREDIT_RESTRICTED_RETENTION_MONTHS": "121"},
		{"CREDIT_RESTRICTED_RETENTION_MONTHS": "two years"},
		{"CREDIT_RETENTION_INTERVAL": "10s"},
		{"CREDIT_RETENTION_INTERVAL": "often"},
	} {
		_, err := readRetentionConfig(env(bad))
		require.Error(t, err, "%v", bad)
		assert.Contains(t, err.Error(), "invalid CREDIT_")
	}
}

// Nothing is connected before the config is vetted.
func TestRun_RejectsInvalidRetentionConfig(t *testing.T) {
	err := run(context.Background(), testEnv(map[string]string{"CREDIT_RESTRICTED_RETENTION_MONTHS": "0"}))
	require.ErrorContains(t, err, "invalid CREDIT_RESTRICTED_RETENTION_MONTHS")
}

// The service refuses to start without the key of the erasure ledger unless APP_ENV is a
// development one.
func TestRun_RefusesToStartWithoutTheErasureKey(t *testing.T) {
	for _, appEnv := range []string{"", "staging"} {
		err := run(context.Background(), testEnv(map[string]string{"APP_ENV": appEnv}))
		require.ErrorIs(t, err, erasure.ErrKeysMissing, "APP_ENV=%q", appEnv)
	}
}

func TestRun_StartsWithTheErasureKeyOutsideDevelopment(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(500 * time.Millisecond); cancel() }()
	require.NoError(t, run(ctx, testEnv(map[string]string{"APP_ENV": "staging", "ERASURE_REF_KEY": strings.Repeat("ab", 32)})))
}

// The erasure consumer is built last: its failures fail the start-up and close the others.
func TestRun_ErasureConsumerFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		createErr error
		subErr    error
		want      string
	}{
		"create":    {createErr: errors.New("channel refused"), want: "failed to create consumer q.credit-check.customer.erasure"},
		"subscribe": {subErr: errors.New("bind refused"), want: "failed to subscribe q.credit-check.customer.erasure: failed to bind evt.customer.deleted"},
	} {
		t.Run(name, func(t *testing.T) {
			orig := newConsumerFunc
			newConsumerFunc = func(_ *amqp.Connection, _, queue string, _ ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
				if queue == erasureQueue {
					return fakeConsumer{err: tc.subErr}, tc.createErr
				}
				return fakeConsumer{}, nil
			}
			defer func() { newConsumerFunc = orig }()

			err := run(context.Background(), testEnv(nil))

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

// The whole path through a real broker and database: a deleted customer's clean history and
// exemptions go, one with open arrears is kept restricted (outcome retained), a late
// evt.customer.updated recreates nothing, a redelivery confirms again, a malformed body is
// dead-lettered, and the retention job deletes a kept row once the arrears are settled.
func TestRun_ErasesACustomerEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "credit_erase_e2e")
	orig := minRetentionInterval
	minRetentionInterval = time.Millisecond
	defer func() { minRetentionInterval = orig }()
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, testEnv(map[string]string{"DB_URL": dbURL, "CREDIT_RETENTION_INTERVAL": "100ms"}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	waitProbe(t, probePort(), "/readyz", http.StatusOK)
	seedHistory(t, dbURL, "('clean-1', now() - interval '3 years', 0, 0)", "('owes-1', now() - interval '3 years', 1, 75.5)", "('settled-1', now() - interval '3 years', 0, 0)")
	db := openTestDB(t, dbURL)
	count := func(query string, args ...any) int {
		var n int
		require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
		return n
	}
	require.NoError(t, db.Exec(`INSERT INTO credit_exemptions (customer_id, reason, granted_by) VALUES ('clean-1', 'knows Jane Doe', 'op')`).Error)

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare(erasure.ConfirmationExchange, "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, erasure.ConfirmationRoutingKey, erasure.ConfirmationExchange, false, nil))
	confirmations, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)
	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()

	// The erase queue is bound asynchronously: publish until its confirmation arrives.
	erase := func(id string, want erasure.Outcome) erasure.Confirmation {
		var got erasure.Confirmation
		require.Eventually(t, func() bool {
			_ = pub.Publish(context.Background(), customerEventsExchange, "evt.customer.deleted", map[string]string{"id": id})
			select {
			case m := <-confirmations:
				var c erasure.Confirmation
				require.NoError(t, json.Unmarshal(m.Body, &c))
				got = c
				return c.Outcome == want
			case <-time.After(time.Second):
				return false
			}
		}, 30*time.Second, 100*time.Millisecond, "no %s confirmation for %s", want, id)
		return got
	}
	keys, err := erasure.LoadConsumerKeys(func(k string) string { return map[string]string{"APP_ENV": "test"}[k] })
	require.NoError(t, err)

	c := erase("clean-1", erasure.OutcomeErased)
	assert.Equal(t, "credit-check", c.Service)
	assert.Equal(t, keys.CustomerRef("clean-1"), c.CustomerRef)
	assert.EqualValues(t, 1, c.Counts["credit_history"])
	assert.EqualValues(t, 1, c.Counts["credit_exemptions"])
	assert.Zero(t, count(`SELECT count(*) FROM credit_history WHERE customer_id = 'clean-1'`))
	assert.Zero(t, count(`SELECT count(*) FROM credit_exemptions`))
	assert.Zero(t, count(`SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE '%clean-1%' OR new_data::text LIKE '%clean-1%' OR new_data::text LIKE '%Jane%'`))
	body, _ := json.Marshal(c)
	assert.NotContains(t, string(body), "clean-1", "the confirmation never carries the id")

	c = erase("owes-1", erasure.OutcomeRetained)
	assert.EqualValues(t, 1, c.Counts["credit_history_kept"])
	assert.Equal(t, 1, count(`SELECT count(*) FROM credit_history WHERE customer_id = 'owes-1' AND erasure_requested_at IS NOT NULL AND customer_since IS NULL`))

	// A late update of the erased customers recreates and changes nothing.
	for _, id := range []string{"clean-1", "owes-1"} {
		require.NoError(t, pub.Publish(context.Background(), customerEventsExchange, "evt.customer.updated",
			map[string]any{"id": id, "validForStart": time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)}))
	}
	// Synchronise on a later event: a new customer is created once the late ones were consumed.
	require.NoError(t, pub.Publish(context.Background(), customerEventsExchange, "evt.customer.created",
		map[string]any{"id": "marker", "validForStart": time.Now().Add(-48 * time.Hour).UTC().Format(time.RFC3339)}))
	require.Eventually(t, func() bool { return count(`SELECT count(*) FROM credit_history WHERE customer_id = 'marker'`) == 1 }, 30*time.Second, 100*time.Millisecond)
	assert.Zero(t, count(`SELECT count(*) FROM credit_history WHERE customer_id = 'clean-1'`))
	assert.Equal(t, 1, count(`SELECT count(*) FROM credit_history WHERE customer_id = 'owes-1' AND customer_since IS NULL`))

	// The redelivery changes nothing and confirms again.
	erase("owes-1", erasure.OutcomeRetained)

	// The retention job (every 100ms here) deletes a kept row once nothing is owed.
	erase("settled-1", erasure.OutcomeErased)
	require.NoError(t, db.Exec(`UPDATE credit_history SET arrears_amount = 0, defaults_last_24_months = 0 WHERE customer_id = 'owes-1'`).Error)
	require.Eventually(t, func() bool { return count(`SELECT count(*) FROM credit_history WHERE customer_id = 'owes-1'`) == 0 },
		30*time.Second, 100*time.Millisecond, "the retention job did not delete the settled row")

	// A malformed body is dead-lettered at once, not retried.
	require.NoError(t, pub.Publish(context.Background(), customerEventsExchange, "evt.customer.deleted", map[string]any{"id": 7}))
	require.Eventually(t, func() bool {
		dch, err := conn.Channel()
		require.NoError(t, err)
		defer func() { _ = dch.Close() }()
		dlq, err := dch.QueueDeclarePassive("q.credit-check.customer.erasure.dlq", true, false, false, false, nil)
		return err == nil && dlq.Messages == 1
	}, 30*time.Second, 200*time.Millisecond, "the malformed body was not dead-lettered")
}
