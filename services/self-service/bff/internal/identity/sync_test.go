package identity

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
)

type flakyProvider struct {
	mu       sync.Mutex
	failures int // how many calls fail before one succeeds
	calls    int
	cleared  []string
	setErr   error
	clearErr error
}

func (p *flakyProvider) SetCustomerID(context.Context, string, string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.setErr != nil {
		return p.setErr
	}
	if p.calls <= p.failures {
		return errors.New("management API PATCH answered 503")
	}
	return nil
}

func (p *flakyProvider) ClearCustomerID(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cleared = append(p.cleared, id)
	return p.clearErr
}

func fastSyncer(p Provider) *Syncer {
	s := NewSyncer(p)
	s.backoff = time.Millisecond
	return s
}

func TestSyncer_RetriesUntilTheWriteSucceeds(t *testing.T) {
	p := &flakyProvider{failures: 2}
	s := fastSyncer(p)
	defer s.Close()
	s.CustomerProvisioned("auth0|a", cust)
	s.Wait()
	if p.calls != 3 {
		t.Errorf("calls = %d, want 3 (two failures, then success)", p.calls)
	}
}

func TestSyncer_GivesUpAfterTheAttempts(t *testing.T) {
	p := &flakyProvider{setErr: errors.New("down")}
	s := fastSyncer(p)
	defer s.Close()
	s.CustomerProvisioned("auth0|a", cust)
	s.Wait()
	if p.calls != defaultAttempts {
		t.Errorf("calls = %d, want %d", p.calls, defaultAttempts)
	}
}

func TestSyncer_CloseStopsTheRetries(t *testing.T) {
	p := &flakyProvider{setErr: errors.New("down")}
	s := NewSyncer(p) // the default 1s backoff: Close must not wait for it
	s.CustomerProvisioned("auth0|a", cust)
	for i := 0; ; i++ {
		p.mu.Lock()
		n := p.calls
		p.mu.Unlock()
		if n >= 1 {
			break
		}
		if i > 2000 {
			t.Fatal("no write attempt")
		}
		time.Sleep(time.Millisecond)
	}
	start := time.Now()
	s.Close()
	if time.Since(start) > 500*time.Millisecond {
		t.Errorf("Close took %v", time.Since(start))
	}
}

func TestSyncer_CancelledBeforeARetryGivesUp(t *testing.T) {
	p := &flakyProvider{}
	s := fastSyncer(p)
	s.cancel()
	p.setErr = errors.New("down")
	s.write("auth0|a", cust) // ctx already done: one attempt, no retry
	if p.calls != 1 {
		t.Errorf("calls = %d, want 1", p.calls)
	}
}

func TestSyncer_SkipsWithoutUserOrCustomer(t *testing.T) {
	p := &flakyProvider{}
	s := fastSyncer(p)
	defer s.Close()
	s.CustomerProvisioned("", cust)
	s.CustomerProvisioned("auth0|a", "")
	s.Wait()
	if p.calls != 0 {
		t.Errorf("calls = %d, want 0", p.calls)
	}
}

type fakeConsumer struct {
	topic   string
	handler rabbitmq.ConsumerHandler
	err     error
}

func (c *fakeConsumer) Subscribe(topic string, h rabbitmq.ConsumerHandler) error {
	c.topic, c.handler = topic, h
	return c.err
}
func (c *fakeConsumer) Close() error { return nil }

func TestSyncer_ErasureConsumer(t *testing.T) {
	ctx := context.Background()
	m := NewMock()
	_ = m.SetCustomerID(ctx, "auth0|a", cust)
	s := fastSyncer(m)
	defer s.Close()
	c := &fakeConsumer{}
	if err := s.Bind(c); err != nil {
		t.Fatal(err)
	}
	if c.topic != CustomerDeletedEvent {
		t.Errorf("topic = %q", c.topic)
	}
	if err := c.handler(ctx, []byte(`{"id":"`+cust+`"}`)); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.Claim("auth0|a"); ok {
		t.Error("an erased customer still gets the claim")
	}
	err := c.handler(ctx, []byte(`not json`))
	if err == nil || !rabbitmq.IsPermanent(err) {
		t.Errorf("a malformed body must be dead-lettered (permanent), got %v", err)
	}
}

func TestSyncer_ErasureFailureIsRetriedByTheConsumer(t *testing.T) {
	p := &flakyProvider{clearErr: errors.New("management API down")}
	s := fastSyncer(p)
	defer s.Close()
	c := &fakeConsumer{}
	_ = s.Bind(c)
	err := c.handler(context.Background(), []byte(`{"id":"`+cust+`"}`))
	if err == nil || rabbitmq.IsPermanent(err) {
		t.Errorf("a failed clear must be a retryable error, got %v", err)
	}
}

func TestSyncer_BindFailure(t *testing.T) {
	if err := fastSyncer(NewMock()).Bind(&fakeConsumer{err: errors.New("no")}); err == nil {
		t.Error("want the subscribe error")
	}
}
