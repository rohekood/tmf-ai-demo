package erasure

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"tmf/pkg/rabbitmq"
)

// Topology of the confirmation (PERSONAL_DATA.md 4.10; scripts/rabbitmq/definitions.json).
const (
	// ConfirmationExchange is the topic exchange every service publishes its confirmation to.
	ConfirmationExchange = "privacy.events"
	// ConfirmationRoutingKey is the routing key of the confirmation.
	ConfirmationRoutingKey = "evt.privacy.customer.erased"
	// ConfirmationQueue is the queue customer-management owns and consumes (its completion
	// ledger), with the dead-letter exchange ConfirmationQueue+".dlx" and DLQ ConfirmationQueue+".dlq".
	ConfirmationQueue = "q.customer.management.erasure.confirmations"
)

// Outcome is what one service's erase did.
type Outcome string

// The outcomes of docs/interfaces/customer-erasure.json.
const (
	OutcomeErased       Outcome = "erased"
	OutcomeNothingFound Outcome = "nothing_found"
	OutcomeRetained     Outcome = "retained"
)

// Confirmation is the body of evt.privacy.customer.erased. It never carries the customer id.
type Confirmation struct {
	CustomerRef string           `json:"customerRef"`
	Service     string           `json:"service"`
	Outcome     Outcome          `json:"outcome"`
	ErasedAt    time.Time        `json:"erasedAt"`
	Counts      map[string]int64 `json:"counts,omitempty"`
}

// NewConfirmation builds the confirmation of one erase. customerID is turned into its customer_ref
// and not kept. counts maps a table to the rows deleted, anonymised or redacted; erasedAt is
// normalised to UTC.
func NewConfirmation(keys *Keys, service, customerID string, outcome Outcome, erasedAt time.Time, counts map[string]int64) (Confirmation, error) {
	if err := ValidateCustomerID(customerID); err != nil {
		return Confirmation{}, err
	}
	c := Confirmation{
		CustomerRef: keys.CustomerRef(customerID), Service: service, Outcome: outcome,
		ErasedAt: erasedAt.UTC(), Counts: counts,
	}
	return c, c.Validate()
}

// Validate checks the required fields of docs/interfaces/customer-erasure.json.
func (c Confirmation) Validate() error {
	switch {
	case !refPattern.MatchString(c.CustomerRef):
		return errors.New("confirmation: customerRef is not a hex HMAC-SHA-256")
	case strings.TrimSpace(c.Service) == "":
		return errors.New("confirmation: service is blank")
	case c.Outcome != OutcomeErased && c.Outcome != OutcomeNothingFound && c.Outcome != OutcomeRetained:
		return fmt.Errorf("confirmation: outcome %q is not erased, nothing_found or retained", c.Outcome)
	case c.ErasedAt.IsZero():
		return errors.New("confirmation: erasedAt is zero")
	}
	return nil
}

// Payload is the JSON body to store in a service's outbox row, in the erase transaction, when the
// service has an outbox: the row's exchange is ConfirmationExchange and its routing key
// ConfirmationRoutingKey.
func (c Confirmation) Payload() ([]byte, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(c)
}

// ConfirmationPublisher publishes a Confirmation directly, for a service with no outbox: after the
// commit of the erase, and again on every redelivery (the erase is idempotent, so the confirmation is
// too).
type ConfirmationPublisher struct {
	pub rabbitmq.Publisher
}

// NewConfirmationPublisher publishes through pub. The exchange is provisioned by definitions.json.
func NewConfirmationPublisher(pub rabbitmq.Publisher) *ConfirmationPublisher {
	return &ConfirmationPublisher{pub: pub}
}

// withoutIdentity returns ctx with the acting identity blanked, under every key pkg/rabbitmq turns
// into a header (X-User-ID, user, Authorization). A confirmation names a service and a customer_ref,
// never a user: a request context may hold the data subject's own id or token (a self-service
// erasure), and the broker, its queues and its dead letters outlive the erase. The correlation id
// and every other value stay.
func withoutIdentity(ctx context.Context) context.Context {
	for _, k := range []any{
		rabbitmq.ContextKeyUserID, rabbitmq.ContextKeyUser,
		rabbitmq.Key(rabbitmq.HeaderUserID), rabbitmq.Key(rabbitmq.HeaderUser), rabbitmq.Key(rabbitmq.HeaderAuthorization),
	} {
		ctx = context.WithValue(ctx, k, nil)
	}
	return ctx
}

// Publish sends c to ConfirmationExchange, with the identity headers stripped whatever ctx holds
// (services need no confirmation context of their own). It is mandatory: with no queue bound the broker returns
// the message and Publish fails (rabbitmq.ErrUnroutable), so a lost confirmation is retried by the
// redelivery instead of silently dropped.
func (p *ConfirmationPublisher) Publish(ctx context.Context, c Confirmation) error {
	if err := c.Validate(); err != nil {
		return err
	}
	return p.pub.Publish(rabbitmq.WithMandatory(withoutIdentity(ctx)), ConfirmationExchange, ConfirmationRoutingKey, c)
}
