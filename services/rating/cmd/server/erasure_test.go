package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	prabbit "tmf/pkg/rabbitmq"
)

// evt.customer.deleted through the real broker: the service's own queue delivers it, the customer's
// charges are anonymised (they stay, under a tombstone id, so the read API no longer finds them by
// the customer), the confirmation is relayed to privacy.events with the HMAC and never the id, and a
// malformed body is dead-lettered instead of blocking the queue.
func TestRun_ErasesTheCustomerOnCustomerDeleted(t *testing.T) {
	dbURL := newDatabase(t, "rating_erase")
	customer := "cust-" + uuid.NewString()
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL, "HTTP_PORT": testProbePort}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + probePort()

	pub, err := prabbit.NewPublisher(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	charges := func(who string) int {
		req, err := http.NewRequest(http.MethodGet, base+"/tmf-api/customerBillManagement/v4/appliedCustomerBillingRate?billingAccount.id="+who, nil)
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+operatorToken())
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out []map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return len(out)
	}
	completed := map[string]any{
		"orderId": uuid.NewString(), "customerId": customer,
		"items": []map[string]any{{"id": "i1", "offeringId": "off-1", "quantity": 1, "currency": "EUR", "itemPrice": []map[string]any{
			{"priceType": "recurring", "unitPrice": 10, "currency": "EUR", "taxRate": 0.2}}}},
	}
	require.Eventually(t, func() bool {
		require.NoError(t, pub.Publish(context.Background(), "ex.domain.order", "evt.order.management.completed", completed))
		return charges(customer) == 1
	}, 30*time.Second, 500*time.Millisecond, "the charge was not created")

	announced := func() int {
		n := 0
		for _, ev := range testPublisher.snapshot() {
			if ev.Key == "evt.billing.charge.created" && strings.Contains(ev.Body, `"id":"`+customer+`"`) {
				n++
			}
		}
		return n
	}
	// The relay announced the charge before the erase (afterwards its row would be scrubbed instead).
	require.Eventually(t, func() bool { return announced() == 1 }, 30*time.Second, 50*time.Millisecond)

	// A malformed body is dead-lettered without retries; the valid one after it is still processed.
	require.Eventually(t, func() bool {
		require.NoError(t, pub.Publish(context.Background(), customerExchange, evtCustomerDeleted, map[string]any{"id": 42}))
		require.NoError(t, pub.Publish(context.Background(), customerExchange, evtCustomerDeleted, map[string]string{"id": customer}))
		return charges(customer) == 0
	}, 30*time.Second, 500*time.Millisecond, "the customer was not erased")

	ref := erasureKeys().CustomerRef(customer)
	require.Eventually(t, func() bool {
		for _, ev := range testPublisher.snapshot() {
			if ev.Key == erasure.ConfirmationRoutingKey && strings.Contains(ev.Body, ref) {
				assert.Equal(t, erasure.ConfirmationExchange, ev.Exchange)
				assert.NotContains(t, ev.Body, customer)
				assert.Contains(t, ev.Body, `"service":"rating"`)
				return true
			}
		}
		return false
	}, 30*time.Second, 50*time.Millisecond, "the confirmation was not relayed")

	// An order of the erased customer that completes afterwards is stored under a tombstone id and
	// announces nothing: the customer does not come back and no bill is started for it.
	late := map[string]any{"orderId": uuid.NewString(), "customerId": customer, "items": completed["items"]}
	require.NoError(t, pub.Publish(context.Background(), "ex.domain.order", "evt.order.management.completed", late))
	time.Sleep(2500 * time.Millisecond) // the order is consumed and two relay polls have run
	assert.Zero(t, charges(customer))
	assert.Equal(t, 1, announced(), "only the charge rated before the erase was announced")
}

// erasureKeys are the keys the service loaded in the tests' development environment.
func erasureKeys() *erasure.Keys {
	k, err := erasure.LoadConsumerKeys(func(k string) string {
		if k == erasure.EnvAppEnv {
			return "test"
		}
		return ""
	})
	if err != nil {
		panic(err)
	}
	return k
}
