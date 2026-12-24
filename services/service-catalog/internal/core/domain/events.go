package domain

// Routing keys of the events the service publishes, on the exchange ex.domain.service. A state
// change of a ServiceSpecification is always accompanied by one of them, written to the outbox in
// the same transaction.
const (
	EvtSpecificationCreated = "evt.service.specification.created"
	EvtSpecificationUpdated = "evt.service.specification.updated"
	EvtSpecificationDeleted = "evt.service.specification.deleted"
)
