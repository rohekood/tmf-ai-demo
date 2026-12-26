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
var ErrLookup = errors.New("customer lookup failed")

// Requester sends a request to an exchange and waits for the reply (rabbitmq.RPCClient).
type Requester interface {
	RequestToExchange(ctx context.Context, exchange, routingKey string, payload any) ([]byte, error)
}

// Customers is the Customer Management query client.
type Customers struct{ r Requester }

var _ ports.Customers = (*Customers)(nil)

// New returns a Customers over r.
func New(r Requester) *Customers { return &Customers{r: r} }

// PartyType asks Customer Management for the customer's party type. A NOT_FOUND reply is
// domain.ErrNotFound; every other failure wraps ErrLookup.
func (c *Customers) PartyType(ctx context.Context, customerID string) (string, error) {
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
