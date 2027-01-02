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

	"tmf/pkg/rabbitmq"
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
// (one consumer, head-of-line) for ~25 s per completed event. After the cool-down the next query
// is a probe: its failure reopens the circuit, any answer (even NOT_FOUND) closes it, and only one
// probe is in flight at a time (half-open).
//
// The breaker must never make recovery worse than having none. A fast failure is retried by the
// consumer (pkg/rabbitmq: DefaultMaxRetries retries, DefaultRetryBackoff doubling), and an event
// that fails its last retry is dead-lettered, so the cool-down has to be over by then: the last
// retry waits DefaultRetryBackoff<<(DefaultMaxRetries-1) (2 s) after the one before it, which
// failed fast, so every event's last attempt is a probe, never a rejection. The cool-down is half
// of that wait (1 s), leaving a margin for the failure that opened the circuit being recorded
// late within the event. Customer Management that is back therefore answers an event within its
// retry window; one that is still down costs the event ~2 probes (Timeout each) instead of 4.
const (
	BreakerThreshold = 3
	BreakerCooldown  = (rabbitmq.DefaultRetryBackoff << (rabbitmq.DefaultMaxRetries - 1)) / 2
)

// ErrCircuitOpen is a failed lookup that was not even tried (it wraps ErrLookup).
var ErrCircuitOpen = fmt.Errorf("%w: circuit open, Customer Management did not answer recently", ErrLookup)

// Requester sends a request to an exchange and waits for the reply (rabbitmq.RPCClient).
type Requester interface {
	RequestToExchange(ctx context.Context, exchange, routingKey string, payload any) ([]byte, error)
}

// Customers is the Customer Management query client.
type Customers struct {
	r            Requester
	now          func() time.Time
	contactToken string

	mu        sync.Mutex
	failures  int
	openUntil time.Time
	probing   bool // a half-open probe is in flight
}

// Option configures New.
type Option func(*Customers)

// WithClock replaces the clock the breaker's cool-down reads (tests).
func WithClock(now func() time.Time) Option { return func(c *Customers) { c.now = now } }

var (
	_ ports.Customers = (*Customers)(nil)
	_ ports.Contacts  = (*Customers)(nil)
)

// WithContactToken sets the shared secret Customer Management requires before it answers a
// contact=email query (its CUSTOMER_CONTACT_QUERY_TOKEN); it is sent with that query only, never
// with the party type query, and never logged. Without it the address is refused (FORBIDDEN, a
// failed lookup).
func WithContactToken(token string) Option { return func(c *Customers) { c.contactToken = token } }

// New returns a Customers over r.
func New(r Requester, opts ...Option) *Customers {
	c := &Customers{r: r, now: time.Now}
	for _, o := range opts {
		o(c)
	}
	return c
}

// allow reports whether a query may be sent: the circuit is closed, or its cool-down is over and
// no other probe is in flight (the caller then is the probe).
func (c *Customers) allow() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.now().Before(c.openUntil) {
		return false
	}
	if c.failures >= BreakerThreshold {
		if c.probing {
			return false
		}
		c.probing = true
	}
	return true
}

// record counts a query's outcome: an answer closes the circuit, a failed lookup counts toward
// opening it (at the threshold, and again with every failed probe), and a query that says nothing
// (its caller gave up, counted is false) only releases the probe.
func (c *Customers) record(counted, ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.probing = false
	switch {
	case !counted:
	case ok:
		c.failures, c.openUntil = 0, time.Time{}
	default:
		c.failures++
		if c.failures >= BreakerThreshold {
			c.openUntil = c.now().Add(BreakerCooldown)
		}
	}
}

// PartyType asks Customer Management for the customer's party type. A NOT_FOUND reply is
// domain.ErrNotFound; every other failure wraps ErrLookup.
func (c *Customers) PartyType(ctx context.Context, customerID string) (string, error) {
	r, err := c.ask(ctx, map[string]string{"customerId": customerID})
	return r.PartyType, err
}

// Email asks Customer Management for the customer's e-mail address (the request adds
// contact=email, which is what makes the reply carry it: the pricing summary other callers read
// never does). An unknown customer, or one with no usable address, is domain.ErrNoContact; every
// other failure wraps ErrLookup. The address is returned to the caller for one send; nothing here
// stores or logs it, and no error carries it.
func (c *Customers) Email(ctx context.Context, customerID string) (string, error) {
	req := map[string]string{"customerId": customerID, "contact": "email"}
	if c.contactToken != "" {
		req["contactToken"] = c.contactToken
	}
	r, err := c.ask(ctx, req)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return "", domain.ErrNoContact
	case err != nil:
		return "", err
	case r.Email == "":
		return "", domain.ErrNoContact
	}
	return r.Email, nil
}

// reply is the part of the answer this service reads.
type reply struct {
	Error     string `json:"error"`
	Code      string `json:"code"`
	PartyType string `json:"partyType"`
	Email     string `json:"email"`
}

// ask runs one query through the circuit breaker.
func (c *Customers) ask(ctx context.Context, request map[string]string) (reply, error) {
	if !c.allow() {
		return reply{}, ErrCircuitOpen
	}
	// A panic inside the requester must not leave the half-open probe slot taken (the circuit
	// would stay open forever): when query does not return, the probe is released, counting nothing.
	recorded := false
	defer func() {
		if !recorded {
			c.record(false, false)
		}
	}()
	r, err := c.query(ctx, request)
	recorded = true
	// A caller that gave up (shutdown, a cancelled request) says nothing about the service.
	c.record(ctx.Err() == nil || err == nil, !errors.Is(err, ErrLookup))
	return r, err
}

func (c *Customers) query(ctx context.Context, request map[string]string) (reply, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	body, err := c.r.RequestToExchange(ctx, Exchange, queryGet, request)
	if err != nil {
		return reply{}, fmt.Errorf("%w: %w", ErrLookup, err)
	}
	var r reply
	if err := json.Unmarshal(bytes.TrimSpace(body), &r); err != nil {
		return reply{}, fmt.Errorf("%w: unreadable reply", ErrLookup)
	}
	switch {
	case r.Code == codeNotFnd && r.Error != "":
		return reply{}, domain.ErrNotFound
	case r.Error != "":
		// The other service's message is not kept: only its code is.
		return reply{}, fmt.Errorf("%w: error reply %q", ErrLookup, r.Code)
	}
	return r, nil
}
