package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"tmf/services/self-service/bff/internal/auth"
	bffrabbit "tmf/services/self-service/bff/internal/transport/rabbitmq"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/testcontainers/testcontainers-go"
	rabbitContainer "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
)

// brokerPeer answers the RPCs of the checkout's three peers over a real broker, the way the
// services do: it consumes a queue bound to the peer's exchange and replies to the caller's
// reply-to with its correlation id.
type brokerPeer struct {
	ch *amqp.Channel
}

func (p *brokerPeer) serve(t *testing.T, exchange, key string, answer func(req map[string]any) any) {
	t.Helper()
	q, err := p.ch.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.ch.QueueBind(q.Name, key, exchange, false, nil); err != nil {
		t.Fatal(err)
	}
	msgs, err := p.ch.Consume(q.Name, "", true, false, false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for d := range msgs {
			var req map[string]any
			_ = json.Unmarshal(d.Body, &req)
			body, _ := json.Marshal(answer(req))
			_ = p.ch.PublishWithContext(context.Background(), "", d.ReplyTo, false, false, amqp.Publishing{
				ContentType: "application/json", CorrelationId: d.CorrelationId, Body: body,
			})
		}
	}()
}

// TestCheckoutCreditPrecheck_ThroughARealBroker drives the checkout through the real handler and
// the BFF's real RPC client over a real RabbitMQ, with the cart and customer peers and Credit
// Check answering on the exchanges and routing keys the services use (gap-025 follow-up: the
// compose-level run is covered by the smoke, tests/e2e publishes the checkout command directly
// and bypasses the pre-check). The Credit Check answer follows the facts the BFF sends, so a
// customer whose request is mangled on the way would be approved here and fail the test.
func TestCheckoutCreditPrecheck_ThroughARealBroker(t *testing.T) {
	ctx := context.Background()
	rabbit, err := rabbitContainer.Run(ctx, "rabbitmq:3-management",
		testcontainers.WithWaitStrategy(wait.ForLog("Server startup complete").WithStartupTimeout(90*time.Second)))
	if err != nil {
		t.Fatalf("start rabbitmq: %v", err)
	}
	t.Cleanup(func() { _ = rabbit.Terminate(ctx) })
	url, err := rabbit.AmqpURL(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := awaitBroker(url, brokerReadyTimeout); err != nil {
		t.Fatalf("rabbitmq container started but the broker is not ready: %v", err)
	}

	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	for _, ex := range []string{cartExchange, customerExchange, partyExchange, pocvExchange, salesExchange} {
		if err := ch.ExchangeDeclare(ex, "topic", true, false, false, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	peer := &brokerPeer{ch: ch}
	// The cart ids are UUIDs derived from the customer, so the cart peer can name the cart's owner.
	cartOf := func(customer string) string { return uuid.NewSHA1(uuid.NameSpaceOID, []byte(customer)).String() }
	peer.serve(t, cartExchange, queryCartGet, func(req map[string]any) any {
		for _, c := range []string{"c-ok", "c-referred", "c-declined"} {
			if cartOf(c) == req["cartId"] {
				return map[string]any{"id": req["cartId"], "customerId": c, "totalPriceAmount": 49.9, "totalPriceCurrency": "EUR"}
			}
		}
		return map[string]any{"error": "cart not found", "code": "NOT_FOUND"}
	})
	// The caller is resolved from the token's email: <customer>@example.test -> party p-<customer> -> customer.
	peer.serve(t, partyExchange, queryPartySearch, func(req map[string]any) any {
		return []map[string]any{{"id": "p-" + strings.TrimSuffix(fmt.Sprint(req["email"]), "@example.test")}}
	})
	peer.serve(t, customerExchange, queryCustomerSearch, func(req map[string]any) any {
		return []map[string]any{{"id": strings.TrimPrefix(fmt.Sprint(req["partyId"]), "p-")}}
	})

	// Submitted checkouts land on a queue the way pocv's consumer would see them.
	sub, err := ch.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.QueueBind(sub.Name, cmdOrderCheckoutSubmit, pocvExchange, false, nil); err != nil {
		t.Fatal(err)
	}
	submitted, err := ch.Consume(sub.Name, "", true, false, false, false, nil)
	if err != nil {
		t.Fatal(err)
	}

	client, err := bffrabbit.NewClient(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	h := NewOrderHandler(client)
	h.EnableCreditPrecheck(true)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	checkout := func(customer string) (int, map[string]any) {
		req := httptest.NewRequest("POST", "/api/orders/checkout", strings.NewReader(`{"cartId":"`+cartOf(customer)+`","customerId":"`+customer+`","paymentDetails":{"token":"tok_mock_visa_4242"}}`))
		req.Header.Set("Authorization", "Bearer t")
		req = req.WithContext(auth.ContextWithEmail(req.Context(), customer+"@example.test"))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return w.Code, body
	}
	assertSubmitted := func(want bool) []byte {
		t.Helper()
		select {
		case d := <-submitted:
			if !want {
				t.Fatalf("checkout command reached the saga: %s", d.Body)
			}
			return d.Body
		case <-time.After(1500 * time.Millisecond):
			if want {
				t.Fatal("approved checkout did not reach the saga")
			}
		}
		return nil
	}

	// Credit Check answers on its own exchange from the customer id in the request (it holds the
	// history itself); the request must carry no credit facts.
	creditPeer := &brokerPeer{ch: ch}
	history := map[string]map[string]any{ // customer id -> the decision Credit Check's store yields
		"c-ok":       {"decision": "approved", "reasons": []string{"TENURE_24M"}},
		"c-referred": {"decision": "referred", "reasons": []string{"ARREARS"}},
		"c-declined": {"decision": "declined", "reasons": []string{"PRIOR_DEFAULTS"}},
	}
	creditAnswer := func(req map[string]any) any {
		if _, forged := req["defaultsLast24Months"]; forged {
			return map[string]any{"error": "the BFF must not send credit facts", "code": "invalid_request"}
		}
		return history[req["customerId"].(string)]
	}

	t.Run("NoCreditCheckRefusesAndNothingIsSubmitted", func(t *testing.T) {
		code, body := checkout("c-ok")
		if code != http.StatusGatewayTimeout {
			t.Fatalf("status %d body %v, want 504 (fail closed)", code, body)
		}
		assertSubmitted(false)
	})

	creditPeer.serve(t, salesExchange, cmdCreditCheckAssess, creditAnswer)

	t.Run("ApprovedIsSubmitted", func(t *testing.T) {
		code, body := checkout("c-ok")
		if code != http.StatusAccepted || body["status"] != "PENDING" {
			t.Fatalf("status %d body %v, want 202 PENDING", code, body)
		}
		if body := assertSubmitted(true); strings.Contains(string(body), "creditReferral") {
			t.Errorf("an approved checkout carries no referral: %s", body)
		}
	})
	t.Run("ReferredIsSubmittedWithTheReferral", func(t *testing.T) {
		code, body := checkout("c-referred")
		if code != http.StatusAccepted || body["status"] != "PENDING" {
			t.Fatalf("status %d body %v, want 202 PENDING: the order is held, not refused", code, body)
		}
		if got := assertSubmitted(true); !strings.Contains(string(got), `"creditReferral":{"reasons":["ARREARS"]}`) {
			t.Errorf("submitted %s, want the referral with its reasons", got)
		}
	})
	t.Run("DeclinedIsRefusedAndNothingIsSubmitted", func(t *testing.T) {
		code, body := checkout("c-declined")
		if code != http.StatusUnprocessableEntity || body["decision"] != "declined" || body["reasons"].([]any)[0] != "PRIOR_DEFAULTS" {
			t.Fatalf("status %d body %v, want 422 declined PRIOR_DEFAULTS", code, body)
		}
		assertSubmitted(false)
	})
}
