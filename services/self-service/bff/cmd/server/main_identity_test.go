package main

import (
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	"tmf/pkg/rabbitmq"
	"tmf/services/self-service/bff/internal/config"
	"tmf/services/self-service/bff/internal/identity"
)

type subscribingConsumer struct {
	mu     sync.Mutex
	topics []string
	err    error
}

func (c *subscribingConsumer) Subscribe(topic string, _ rabbitmq.ConsumerHandler) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.topics = append(c.topics, topic)
	return c.err
}
func (c *subscribingConsumer) Close() error { return nil }

type consumerCall struct{ exchange, queue string }

// recordConsumers makes newConsumerFunc record its calls; the erasure consumer (any call for the
// customer.events exchange) is the returned one and loses its connection through the returned channel.
func recordConsumers(t *testing.T) (calls *[]consumerCall, erasure *subscribingConsumer, lost chan *amqp.Error) {
	t.Helper()
	calls = &[]consumerCall{}
	erasure = &subscribingConsumer{}
	lost = make(chan *amqp.Error, 1)
	newConsumerFunc = func(_, exchange, queue string, _ ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, <-chan *amqp.Error, error) {
		*calls = append(*calls, consumerCall{exchange, queue})
		if exchange == customerEventsExchange {
			return erasure, lost, nil
		}
		return &mockConsumer{}, make(chan *amqp.Error), nil
	}
	return calls, erasure, lost
}

func runUntilServed(t *testing.T) <-chan error {
	t.Helper()
	served := make(chan struct{})
	listenAndServeFunc = func(*http.Server) error {
		close(served)
		return http.ErrServerClosed
	}
	done := runAsync()
	select {
	case <-served:
	case err := <-done:
		t.Fatalf("run() exited before serving: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("run() never reached ListenAndServe")
	}
	return done
}

// Off by default: no identity provider, no erasure consumer, even without APP_ENV.
func TestRun_IdentityProviderOffByDefault(t *testing.T) {
	stubDeps(t)
	t.Setenv("IDENTITY_PROVIDER", "")
	t.Setenv("IDENTITY_ERASURE_QUEUE", "")
	calls, _, _ := recordConsumers(t)
	done := runUntilServed(t)
	interruptSelf(t)
	if err := <-done; err != nil {
		t.Fatalf("run() = %v", err)
	}
	if len(*calls) != 1 || (*calls)[0].queue != sharedEventsQueue {
		t.Errorf("consumers = %+v, want only the events queue", *calls)
	}
}

func TestRun_IdentityMockWithoutErasureQueue(t *testing.T) {
	stubDeps(t)
	t.Setenv("APP_ENV", "test")
	t.Setenv("IDENTITY_PROVIDER", "mock")
	t.Setenv("IDENTITY_ERASURE_QUEUE", "")
	calls, _, _ := recordConsumers(t)
	done := runUntilServed(t)
	interruptSelf(t)
	if err := <-done; err != nil {
		t.Fatalf("run() = %v", err)
	}
	if len(*calls) != 1 {
		t.Errorf("consumers = %+v, want only the events queue (the erasure consumer is gated off)", *calls)
	}
}

func TestRun_IdentityErasureConsumerIsBoundWhenTheQueueIsSet(t *testing.T) {
	stubDeps(t)
	t.Setenv("APP_ENV", "test")
	t.Setenv("IDENTITY_PROVIDER", "mock")
	t.Setenv("IDENTITY_ERASURE_QUEUE", "q.bff.customer.erasure")
	calls, erasure, _ := recordConsumers(t)
	done := runUntilServed(t)
	interruptSelf(t)
	if err := <-done; err != nil {
		t.Fatalf("run() = %v", err)
	}
	if len(*calls) != 2 || (*calls)[1] != (consumerCall{"customer.events", "q.bff.customer.erasure"}) {
		t.Errorf("consumers = %+v", *calls)
	}
	if len(erasure.topics) != 1 || erasure.topics[0] != "evt.customer.deleted" {
		t.Errorf("subscribed = %v", erasure.topics)
	}
}

func TestRun_IdentityErasureConsumerLossExits(t *testing.T) {
	stubDeps(t)
	t.Setenv("APP_ENV", "test")
	t.Setenv("IDENTITY_PROVIDER", "mock")
	t.Setenv("IDENTITY_ERASURE_QUEUE", "q.bff.customer.erasure")
	_, _, lost := recordConsumers(t)
	listenAndServeFunc = func(*http.Server) error { return http.ErrServerClosed }
	lost <- &amqp.Error{Code: amqp.ConnectionForced, Reason: "CONNECTION_FORCED"}
	select {
	case err := <-runAsync():
		if err == nil || !strings.Contains(err.Error(), "identity erasure consumer") {
			t.Fatalf("run() = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("run did not exit on erasure consumer loss")
	}
}

func TestRun_IdentityErasureConsumerFailures(t *testing.T) {
	t.Setenv("APP_ENV", "test")
	t.Setenv("IDENTITY_PROVIDER", "mock")
	t.Setenv("IDENTITY_ERASURE_QUEUE", "q.bff.customer.erasure")

	t.Run("create", func(t *testing.T) {
		stubDeps(t)
		newConsumerFunc = func(_, exchange, _ string, _ ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, <-chan *amqp.Error, error) {
			if exchange == customerEventsExchange {
				return nil, nil, errors.New("queue missing")
			}
			return &mockConsumer{}, make(chan *amqp.Error), nil
		}
		if err := run(); err == nil || !strings.Contains(err.Error(), "failed to create erasure consumer") {
			t.Errorf("run() = %v", err)
		}
	})
	t.Run("subscribe", func(t *testing.T) {
		stubDeps(t)
		_, erasure, _ := recordConsumers(t)
		erasure.err = errors.New("nope")
		if err := run(); err == nil || !strings.Contains(err.Error(), "failed to subscribe") {
			t.Errorf("run() = %v", err)
		}
	})
}

func TestRun_RefusesTheMockIdentityProviderInProduction(t *testing.T) {
	stubDeps(t)
	t.Setenv("APP_ENV", "") // unset means production
	t.Setenv("IDENTITY_PROVIDER", "mock")
	t.Setenv("IDENTITY_PROVIDER_ALLOW_MOCK", "")
	if err := run(); err == nil || !strings.Contains(err.Error(), "IDENTITY_PROVIDER") {
		t.Errorf("run() = %v, want the mock refused", err)
	}
}

func TestNewIdentityProvider(t *testing.T) {
	cfg := &config.Config{Auth0Domain: "t.eu.auth0.com", Identity: config.IdentityConfig{Provider: config.IdentityProviderMock}}
	if _, ok := newIdentityProvider(cfg).(*identity.Mock); !ok {
		t.Error("mock provider expected")
	}
	cfg.Identity = config.IdentityConfig{Provider: config.IdentityProviderAuth0, ClientID: "i", ClientSecret: "s"}
	if _, ok := newIdentityProvider(cfg).(*identity.Auth0); !ok {
		t.Error("auth0 provider expected")
	}
}
