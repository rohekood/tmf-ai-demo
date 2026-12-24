// Package domain holds the Agreement entities and rules, free of any framework.
package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// Signature states (TMF651 AgreementAuthorization.state). An agreement waits for the customer's
// signature; the customer signs or declines it, once.
const (
	SignatureAwaiting = "awaiting"
	SignatureSigned   = "signed"
	SignatureDeclined = "declined"
)

// Signature representations (TMF651 AgreementAuthorization.signatureRepresentation): how the
// customer's answer was given. A PATCH that names none is a digital signature.
const (
	RepresentationDigital = "digital"
	RepresentationWritten = "written"
)

// Agreement statuses (TMF651 Agreement.status), derived from the signature state: an agreement
// is in progress until it is signed (approved) or declined (rejected).
const (
	StatusInProgress = "inProgress"
	StatusApproved   = "approved"
	StatusRejected   = "rejected"
)

// TypeCustomer is the agreementType of the agreements this service creates: the customer's
// contract for an order.
const TypeCustomer = "customer"

// SagaCompleted is the status of evt.order.saga.status.changed that marks an order as completed:
// the checkout saga has reserved the resources, authorised the payment and created the order.
const SagaCompleted = "COMPLETED"

// ErrInvalidEvent marks an event that can never be processed, however often it is redelivered:
// the caller dead-letters it instead of retrying.
var ErrInvalidEvent = errors.New("invalid order event")

// ErrOrderNotFound is returned by the order source when the completed order does not exist.
var ErrOrderNotFound = errors.New("order not found")

// ErrOrderRejected is returned by the order source when Order Management answers with a client
// error that retrying cannot change (any 4xx but 404, 408 and 429).
var ErrOrderRejected = errors.New("order rejected by order management")

// ErrNotFound is returned when no agreement has the requested id.
var ErrNotFound = errors.New("agreement not found")

// ErrInvalidSignature is returned for a signature request that names a state other than signed
// or declined, or a representation other than digital or written.
var ErrInvalidSignature = errors.New("invalid signature request")

// ErrInvalidTransition is returned when the agreement was already answered the other way.
var ErrInvalidTransition = errors.New("the agreement was already signed or declined")

// ErrExpired is returned when the agreement is past its validity and can no longer be answered.
var ErrExpired = errors.New("the agreement is past its validity")

// OrderCompletedEvent is evt.order.saga.status.changed: the checkout saga's status, and the id of
// the order once Order Management created it.
type OrderCompletedEvent struct {
	SagaID  string
	OrderID string
	Status  string
}

// Validate rejects a COMPLETED event whose orderId is not a UUID: there is no order to read the
// agreement from. Events of any other status are never validated, they are ignored.
func (e OrderCompletedEvent) Validate() error {
	if _, err := uuid.Parse(e.OrderID); err != nil {
		return fmt.Errorf("%w: orderId %q is not a UUID", ErrInvalidEvent, e.OrderID)
	}
	return nil
}

// PendingOrder is a completed order whose agreement is still to be created: the first attempt
// failed in a way that may pass (Order Management down, the database unavailable).
type PendingOrder struct {
	OrderID   string
	SagaID    string
	LastError string
	CreatedAt time.Time
}

// Permanent reports whether err can never pass however often the order is retried.
func Permanent(err error) bool {
	return errors.Is(err, ErrInvalidEvent) || errors.Is(err, ErrOrderNotFound) || errors.Is(err, ErrOrderRejected)
}

// Order is what Agreement Management needs from a completed ProductOrder: who ordered and what.
type Order struct {
	ID         string
	SagaID     string
	CustomerID string
	// Items are the order's product order items as a JSON array, exactly as the order holds them.
	Items []byte
}

// Item is one product order item the agreement covers.
type Item struct {
	// ID is the order item's own id, else its position in the order.
	ID         string `json:"id"`
	OfferingID string `json:"offeringId"`
}

// Term is one term or condition of an agreement.
type Term struct {
	ID          string `json:"id"`
	Description string `json:"description"`
}

// StandardTerms are the terms every agreement is created with: the first slice has one standard
// customer agreement, no per-offering terms. They are stored with the agreement, so changing
// them later never rewrites an agreement already signed.
func StandardTerms() []Term {
	return []Term{
		{ID: "standard-terms", Description: "Standard terms and conditions of the customer agreement for the ordered products."},
		{ID: "minimum-term", Description: "The agreement is valid for its validity period; it can be signed or declined once, until the period ends."},
	}
}

// Agreement is one TMF651 customer agreement, created when an order completes: one per order.
type Agreement struct {
	ID string
	// OrderID is the product order the agreement was created for; it is unique, so a redelivered
	// event creates nothing twice.
	OrderID    string
	SagaID     string
	CustomerID string
	Name       string
	Type       string
	Version    int
	Items      []Item
	Terms      []Term
	// ValidFrom and ValidUntil are the validity period: the agreement can only be answered
	// within it.
	ValidFrom  time.Time
	ValidUntil time.Time
	// SignatureState is awaiting, signed or declined; SignatureRepresentation and SignedAt are
	// set once it is answered.
	SignatureState          string
	SignatureRepresentation string
	SignedAt                *time.Time
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

// Status is the TMF651 status: in progress until the customer signs (approved) or declines
// (rejected).
func (a Agreement) Status() string {
	switch a.SignatureState {
	case SignatureSigned:
		return StatusApproved
	case SignatureDeclined:
		return StatusRejected
	}
	return StatusInProgress
}

// AgreementOf builds the agreement of a completed order: awaiting signature, valid for validity
// from now, covering one item per order item. An item's id is the order item's own id, else its
// position. An order whose items are not a JSON array of objects can never yield an agreement
// (ErrInvalidEvent).
func AgreementOf(o Order, now time.Time, validity time.Duration) (Agreement, error) {
	var raw []struct {
		ID         string `json:"id"`
		OfferingID string `json:"offeringId"`
	}
	if len(o.Items) > 0 {
		if err := json.Unmarshal(o.Items, &raw); err != nil {
			return Agreement{}, fmt.Errorf("%w: order %s items: %v", ErrInvalidEvent, o.ID, err)
		}
	}
	items := make([]Item, len(raw))
	for i, it := range raw {
		items[i] = Item{ID: it.ID, OfferingID: it.OfferingID}
		if it.ID == "" {
			items[i].ID = strconv.Itoa(i)
		}
	}
	now = stored(now)
	return Agreement{
		ID: uuid.NewString(), OrderID: o.ID, SagaID: o.SagaID, CustomerID: o.CustomerID,
		Name: "Customer agreement for order " + o.ID, Type: TypeCustomer, Version: 1,
		Items: items, Terms: StandardTerms(), ValidFrom: now, ValidUntil: now.Add(validity),
		SignatureState: SignatureAwaiting, CreatedAt: now, UpdatedAt: now,
	}, nil
}

// Sign answers the agreement: state is signed or declined, representation digital or written
// (empty: digital). Answering the same way again changes nothing (changed is false), so a retried
// request is safe; answering the other way, or after the validity ended, is refused.
func (a Agreement) Sign(state, representation string, now time.Time) (signed Agreement, changed bool, err error) {
	if state != SignatureSigned && state != SignatureDeclined {
		return a, false, fmt.Errorf("%w: state must be %q or %q", ErrInvalidSignature, SignatureSigned, SignatureDeclined)
	}
	if representation == "" {
		representation = RepresentationDigital
	}
	if representation != RepresentationDigital && representation != RepresentationWritten {
		return a, false, fmt.Errorf("%w: signatureRepresentation must be %q or %q", ErrInvalidSignature, RepresentationDigital, RepresentationWritten)
	}
	if a.SignatureState == state {
		return a, false, nil
	}
	if a.SignatureState != SignatureAwaiting {
		return a, false, ErrInvalidTransition
	}
	if now.After(a.ValidUntil) {
		return a, false, ErrExpired
	}
	now = stored(now)
	a.SignatureState, a.SignatureRepresentation, a.SignedAt, a.UpdatedAt = state, representation, &now, now
	return a, true, nil
}

// stored is now as the database keeps it (UTC, microseconds), so what a response reports is what
// a later read returns.
func stored(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }
