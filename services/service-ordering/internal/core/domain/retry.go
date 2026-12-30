package domain

import "fmt"

// EvtTroubleTicketResolved is the event this service consumes from q.service.ordering.assurance
// (bound to ex.domain.assurance): an operator resolved a trouble ticket of Assurance.
const EvtTroubleTicketResolved = "evt.troubleticket.resolved"

// The part of a resolved ticket that makes a retry: a ticket Assurance opened for a failed service
// order (source serviceOrderFailed) resolved with resolutionCode retry. Any other resolutionCode
// means the operator fixed it another way, and nothing is retried.
const (
	TicketSourceServiceOrderFailed = "serviceOrderFailed"
	ResolutionRetry                = "retry"
)

// retryInfix joins the product order id and the ticket id in the externalId of a retry.
const retryInfix = ":retry:"

// RetryCommand asks for the retry of the failed service order of a resolved fallout ticket.
type RetryCommand struct {
	// TicketID is the resolved ticket; the retry is idempotent per ticket.
	TicketID string
	// ServiceOrderID is the failed service order the ticket was opened for.
	ServiceOrderID string
}

// Validate refuses a command that can never be processed: the ids are Assurance's and this
// service's own, both canonical UUIDs.
func (c RetryCommand) Validate() error {
	if !IsCanonicalUUID(c.TicketID) {
		return invalid("troubleTicket.id must be a canonical UUID")
	}
	if !IsCanonicalUUID(c.ServiceOrderID) {
		return invalid("troubleTicket.serviceOrderId must be a canonical UUID")
	}
	return nil
}

// ProductOrderID is the id of the product order the service order fulfils: its orderId, else its
// externalId (an order stored over REST may carry only the latter, which is then the product order
// id by convention).
func (o Order) ProductOrderID() string {
	if o.OrderID != "" {
		return o.OrderID
	}
	return o.ExternalID
}

// RetryExternalID is the externalId of the retry of a failed order of the product order for the
// ticket: "<productOrderId>:retry:<ticketId>". A failed order is final and the external id is
// unique, so the retry needs an id of its own; deriving it from the ticket makes the retry
// idempotent per ticket (a redelivered event finds the order it stored), and from the product order
// id, not the failed order's externalId, keeps a retry of a retry from growing a suffix per round.
func RetryExternalID(productOrderID, ticketID string) string {
	return fmt.Sprintf("%s%s%s", productOrderID, retryInfix, ticketID)
}

// RetryRequest is the command that places the retry of the failed order: the same items (and the
// same saga and customer ids) under the retry's externalId, with orderId naming the product order,
// which is how Order Management and the others tie the retry to it (the externalId is no longer the
// product order id).
func (o Order) RetryRequest(ticketID string) OrderRequest {
	productOrderID := o.ProductOrderID()
	r := OrderRequest{
		ExternalID: RetryExternalID(productOrderID, ticketID), OrderID: productOrderID, SagaID: o.SagaID, CustomerID: o.CustomerID,
	}
	for _, it := range o.Items {
		r.Items = append(r.Items, ItemRequest{
			ID: it.ID, Action: it.Action, Terminates: it.Terminates, ProductOrderItemID: it.ProductOrderItemID, OfferingID: it.OfferingID,
			SpecificationID: it.SpecificationID, SpecificationType: it.SpecificationType,
			Characteristics: it.Characteristics, Relationships: it.Relationships,
		})
	}
	return r
}
