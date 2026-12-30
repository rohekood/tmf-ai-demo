package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/apiauth/apiauthtest"
	"tmf/pkg/outbox"
	"tmf/pkg/rabbitmq"
)

// brokerDown is a publisher whose broker is unreachable while down is set: it fails every publish
// of evt.payment.refunded, as a broker that is briefly unavailable does, and counts the failures.
type brokerDown struct {
	rabbitmq.Publisher
	down     atomic.Bool
	failures atomic.Int32
}

func (b *brokerDown) Publish(ctx context.Context, exchange, key string, body any) error {
	if b.down.Load() && key == "evt.payment.refunded" {
		b.failures.Add(1)
		return errors.New("broker unavailable")
	}
	return b.Publisher.Publish(ctx, exchange, key, body)
}

func TestRun_RefusesToStartWithoutAuthConfiguration(t *testing.T) {
	for name, vars := range map[string]map[string]string{
		"no issuer":          {"AUTH_ISSUER_URL": "-"},
		"no audience":        {"AUTH_AUDIENCE": "-"},
		"plain http in prod": {"APP_ENV": "production"},
	} {
		t.Run(name, func(t *testing.T) {
			for k, v := range vars {
				if v == "-" {
					vars[k] = ""
				}
			}
			// A database that cannot be reached: the refusal must come before it is opened.
			vars["DB_URL"] = "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable"
			vars["GATEWAY_ALLOW_MOCK"] = "true"
			err := run(context.Background(), envWith(vars))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "AUTH_")
			assert.NotContains(t, err.Error(), "connect", "refused before the database is opened")
		})
	}
}

// refundEvents collects evt.payment.refunded from the broker.
func refundEvents(t *testing.T) <-chan map[string]any {
	t.Helper()
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.order", "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, "evt.payment.refunded", "ex.domain.order", false, nil))
	msgs, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)
	out := make(chan map[string]any, 32)
	go func() {
		for d := range msgs {
			var m map[string]any
			if json.Unmarshal(d.Body, &m) == nil {
				out <- m
			}
		}
	}()
	return out
}

func await(t *testing.T, ch <-chan map[string]any) map[string]any {
	t.Helper()
	select {
	case m := <-ch:
		return m
	case <-time.After(30 * time.Second):
		t.Fatal("no evt.payment.refunded")
		return nil
	}
}

// auditedUsers are the users the audit trigger recorded for changes of the payment.
func auditedUsers(t *testing.T, dbURL, paymentID string) []string {
	t.Helper()
	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	defer func() { _ = sqlDB.Close() }()
	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'payments'
		AND action = 'U' AND new_data->>'id' = ? AND new_data->>'status' = 'refunded' ORDER BY action_tstamp_clk`, paymentID).Scan(&users).Error)
	return users
}

// The operator's refund over the real service, database and broker: a bill payment is refunded
// once however many times and however concurrently it is asked, the notice names the billing
// account, the audit user is the operator's subject, and only a token with the scope may do it.
func TestRun_OperatorRefundOfABillPaymentEndToEnd(t *testing.T) {
	port := boundPort(t)
	dbURL := newDatabase(t, "refund")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL})) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + port()
	events := refundEvents(t)

	const accounts = "/tmf-api/accountManagement/v4/billingAccount"
	const payments = "/tmf-api/paymentManagement/v4/payment"
	customer := uuid.NewString()
	billID := uuid.NewString()
	code, _, acc := call(t, http.MethodPost, base+accounts, `{"relatedParty":[{"id":"`+customer+`","role":"customer"}]}`)
	require.Equal(t, http.StatusCreated, code)
	accountID := acc["id"].(string)
	capture := func(key, method, item string) map[string]any {
		body := `{"amount":{"unit":"EUR","value":19.99},"account":{"id":"` + accountID + `"},"paymentMethod":{"id":"` + method + `"}` + item + `}`
		code, _, p := call(t, http.MethodPost, base+payments, body, "Idempotency-Key", key)
		require.Equal(t, http.StatusCreated, code)
		return p
	}
	bill := capture("bill-1", "pm-1", `,"paymentItem":[{"item":{"id":"`+billID+`","@referredType":"CustomerBill"}}]`)
	checkout := capture("checkout-1", "pm-1", "")
	declined := capture("bill-2", "pm-declined", `,"paymentItem":[{"item":{"id":"`+billID+`","@referredType":"CustomerBill"}}]`)
	require.Equal(t, "declined", declined["status"])
	refund := func(id, token, body string) (int, http.Header, map[string]any) {
		return callAs(t, token, http.MethodPost, base+payments+"/"+id+"/refund", body)
	}
	operator := testIssuer.Token(apiauthtest.Claims{Sub: "operator-7", Scopes: []string{"payment:refund:any"}})
	billPath := bill["id"].(string)

	// Not without a token with the scope.
	code, _, _ = refund(billPath, "", `{"reason":"x"}`)
	assert.Equal(t, http.StatusUnauthorized, code)
	code, _, _ = refund(billPath, testIssuer.Token(apiauthtest.Claims{Sub: "nosy", Scopes: []string{"bill:read"}}), `{"reason":"x"}`)
	assert.Equal(t, http.StatusForbidden, code)
	code, _, got := call(t, http.MethodGet, base+payments+"/"+billPath, "")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "done", got["status"], "nothing was refunded by the refusals")
	assert.Empty(t, events)

	// Not what is no bill payment, or was never captured.
	code, _, body := refund(checkout["id"].(string), operator, `{"reason":"x"}`)
	assert.Equal(t, http.StatusUnprocessableEntity, code)
	assert.Equal(t, "notBillPayment", body["code"])
	code, _, body = refund(declined["id"].(string), operator, `{"reason":"x"}`)
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "notRefundable", body["code"])
	code, _, _ = refund(uuid.NewString(), operator, `{"reason":"x"}`)
	assert.Equal(t, http.StatusNotFound, code)
	assert.Empty(t, events)

	// Eight operators at once refund it once; every one is answered and announced.
	var wg sync.WaitGroup
	var mu sync.Mutex
	replayed, fresh := 0, 0
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, hdr, m := refund(billPath, operator, `{"reason":"paid twice"}`)
			assert.Equal(t, http.StatusOK, code)
			assert.Equal(t, "refunded", m["status"])
			mu.Lock()
			defer mu.Unlock()
			if hdr.Get("Idempotent-Replayed") == "true" {
				replayed++
			} else {
				fresh++
			}
		}()
	}
	wg.Wait()
	assert.Equal(t, 1, fresh, "one call gave the money back")
	assert.Equal(t, 7, replayed)

	first := await(t, events)
	assert.Equal(t, accountID, first["billingAccountId"])
	assert.Equal(t, customer, first["customerId"])
	assert.Equal(t, billID, first["billId"])
	assert.Equal(t, billPath, first["paymentId"])
	assert.Equal(t, map[string]any{"value": "19.99", "currency": "EUR"}, first["amount"])
	assert.NotEmpty(t, first["reference"])
	results := map[string]int{first["result"].(string): 1}
	for range 7 {
		results[await(t, events)["result"].(string)]++
	}
	assert.Equal(t, map[string]int{"refunded": 1, "already_refunded": 7}, results)

	code, _, got = call(t, http.MethodGet, base+payments+"/"+billPath, "")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, "refunded", got["status"])
	assert.Equal(t, []string{"operator-7"}, auditedUsers(t, dbURL, billPath), "the audit user is the operator's subject")
}

// callAs is call with a bearer token (none when empty).
func callAs(t *testing.T, token, method, url, body string) (int, http.Header, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewBufferString(body))
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, resp.Header, out
}

// The loss of the notice is recoverable without an operator retry: with the broker unavailable the
// refund is stored and answered 200 (not 502), the event waits in the outbox, and the relay
// delivers it once the broker is back. A repeat of the request is answered and announced again;
// both notices carry the same payment, so a consumer that tolerates a duplicate is told once more.
func TestRun_RefundNoticeSurvivesAnUnavailableBroker(t *testing.T) {
	flaky := &brokerDown{}
	flaky.down.Store(true)
	oldNew := newPublisher
	newPublisher = func(url string) (rabbitmq.Publisher, error) {
		p, err := oldNew(url)
		flaky.Publisher = p
		return flaky, err
	}
	t.Cleanup(func() { newPublisher = oldNew })
	pruned := make(chan struct{}, 1)
	oldPrune := runOutboxPruner
	runOutboxPruner = func(ctx context.Context, p *outbox.Pruner) {
		select {
		case pruned <- struct{}{}:
		default:
		}
		oldPrune(ctx, p)
	}
	t.Cleanup(func() { runOutboxPruner = oldPrune })

	port := boundPort(t)
	dbURL := newDatabase(t, "refundoutbox")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": dbURL})) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + port()
	events := refundEvents(t)

	customer, billID := uuid.NewString(), uuid.NewString()
	code, _, acc := call(t, http.MethodPost, base+"/tmf-api/accountManagement/v4/billingAccount", `{"relatedParty":[{"id":"`+customer+`","role":"customer"}]}`)
	require.Equal(t, http.StatusCreated, code)
	code, _, p := call(t, http.MethodPost, base+"/tmf-api/paymentManagement/v4/payment",
		`{"amount":{"unit":"EUR","value":19.99},"account":{"id":"`+acc["id"].(string)+`"},"paymentMethod":{"id":"pm-1"},"paymentItem":[{"item":{"id":"`+billID+`","@referredType":"CustomerBill"}}]}`,
		"Idempotency-Key", "bill-1")
	require.Equal(t, http.StatusCreated, code)
	operator := testIssuer.Token(apiauthtest.Claims{Sub: "operator-7", Scopes: []string{"payment:refund:any"}})

	code, _, got := callAs(t, operator, http.MethodPost, base+"/tmf-api/paymentManagement/v4/payment/"+p["id"].(string)+"/refund", `{"reason":"paid twice"}`)
	require.Equal(t, http.StatusOK, code, "the refund is stored, so it is answered ok whatever the broker does")
	assert.Equal(t, "refunded", got["status"])

	require.Eventually(t, func() bool { return flaky.failures.Load() >= 1 }, 30*time.Second, 50*time.Millisecond, "the relay tried")
	select {
	case m := <-events:
		t.Fatalf("delivered while the broker was down: %v", m)
	default:
	}

	flaky.down.Store(false)
	m := await(t, events)
	assert.Equal(t, p["id"], m["paymentId"])
	assert.Equal(t, customer, m["customerId"])
	assert.Equal(t, acc["id"], m["billingAccountId"])
	assert.Equal(t, "refunded", m["result"])
	select {
	case <-pruned:
	case <-time.After(10 * time.Second):
		t.Fatal("the outbox pruner did not start")
	}
}

func TestRun_RejectsAnInvalidOutboxRetentionBeforeConnecting(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{
		"ACCOUNT_PAYMENT_OUTBOX_RETENTION": "soon", "DB_URL": "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable",
	}))
	require.ErrorContains(t, err, "ACCOUNT_PAYMENT_OUTBOX_RETENTION")
}
