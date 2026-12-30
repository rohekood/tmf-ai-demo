// Package customer reads what Customer Engagement needs to know of a customer from Customer
// Management over RabbitMQ request-reply (query.customer.get on customer.events, the pricing
// summary reply). The service declares no queue for it: replies come back on the RPC client's
// direct reply-to.
package customer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"tmf/services/customer-engagement/internal/core/domain"
	"tmf/services/customer-engagement/internal/core/ports"
)

// Exchange and routing key of the query (bound in scripts/rabbitmq/definitions.json).
const (
	Exchange   = "customer.events"
	queryGet   = "query.customer.get"
	codeNotFnd = "NOT_FOUND"
)

// Timeout bounds one query: a customer service that does not answer must not hang the event.
const Timeout = 5 * time.Second

// ErrLookup is a failure of the query itself (no answer, an unreadable or erroneous reply): the
// lookup is retried, never read as "unknown customer".
var ErrLookup = domain.ErrCustomerLookup

// The circuit breaker: after BreakerThreshold consecutive failed lookups (no answer, an unreadable
// or erroneous reply) the client fails fast with ErrCircuitOpen for BreakerCooldown instead of
// waiting Timeout per query, so a Customer Management outage does not stall q.customer.engagement
// (one consumer, head-of-line) for ~25 s per completed event. The event is dead-lettered as a
// failed lookup (replayable by an operator) within the retry backoff. After the cool-down the next
// query is a probe: its failure reopens the circuit, any answer (even NOT_FOUND) closes it.
const (
	BreakerThreshold = 3
	BreakerCooldown  = 15 * time.Second
)

// ErrCircuitOpen is a failed lookup that was not even tried (it wraps ErrLookup).
var ErrCircuitOpen = fmt.Errorf("%w: circuit open, Customer Management did not answer recently", ErrLookup)

// Requester sends a request to an exchange and waits for the reply (rabbitmq.RPCClient).
type Requester interface {
	RequestToExchange(ctx context.Context, exchange, routingKey string, payload any) ([]byte, error)
}

// Customers is the Customer Management query client.
type Customers struct {
	r   Requester
	now func() time.Time

	mu        sync.Mutex
	failures  int
	openUntil time.Time
}

// Option configures New.
type Option func(*Customers)

// WithClock replaces the clock the breaker's cool-down reads (tests).
func WithClock(now func() time.Time) Option { return func(c *Customers) { c.now = now } }

var _ ports.Customers = (*Customers)(nil)

// New returns a Customers over r.
func New(r Requester, opts ...Option) *Customers {
	c := &Customers{r: r, now: time.Now}
	for _, o := range opts {
		o(c)
	}
	return c
}

// allow reports whether a query may be sent (the circuit is closed or its cool-down is over).
func (c *Customers) allow() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.now().Before(c.openUntil)
}

// record counts a query's outcome: an answer closes the circuit, a failed lookup counts toward
// opening it (at the threshold, and again with every failed probe).
func (c *Customers) record(ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ok {
		c.failures, c.openUntil = 0, time.Time{}
		return
	}
	c.failures++
	if c.failures >= BreakerThreshold {
		c.openUntil = c.now().Add(BreakerCooldown)
	}
}

// PartyType asks Customer Management for the customer's party type. A NOT_FOUND reply is
// domain.ErrNotFound; every other failure wraps ErrLookup.
func (c *Customers) PartyType(ctx context.Context, customerID string) (string, error) {
	if !c.allow() {
		return "", ErrCircuitOpen
	}
	partyType, err := c.query(ctx, customerID)
	// A caller that gave up (shutdown, a cancelled request) says nothing about the service.
	if ctx.Err() == nil || err == nil {
		c.record(!errors.Is(err, ErrLookup))
	}
	return partyType, err
}

func (c *Customers) query(ctx context.Context, customerID string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	body, err := c.r.RequestToExchange(ctx, Exchange, queryGet, map[string]string{"customerId": customerID})
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrLookup, err)
	}
	var reply struct {
		Error     string `json:"error"`
		Code      string `json:"code"`
		PartyType string `json:"partyType"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(body), &reply); err != nil {
		return "", fmt.Errorf("%w: unreadable reply", ErrLookup)
	}
	switch {
	case reply.Code == codeNotFnd && reply.Error != "":
		return "", domain.ErrNotFound
	case reply.Error != "":
		// The other service's message is not kept: only its code is.
		return "", fmt.Errorf("%w: error reply %q", ErrLookup, reply.Code)
	}
	return reply.PartyType, nil
}
