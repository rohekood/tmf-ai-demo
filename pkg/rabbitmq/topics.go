package rabbitmq

// Query Topics
const (
	QueryInventoryResourceCapacity = "query.inventory.resource.capacity"
	QueryGISGeographyCheck         = "query.gis.geography.check"
	QueryCartGet                   = "query.cart.get"
	EvtCartSessionUpdated          = "evt.cart.session.updated"
	EvtCartSessionPriced           = "evt.cart.session.priced"
	EvtCartItemAddFailed           = "evt.cart.item.add_failed"
	CmdCartPriceUpdate             = "cmd.cart.price.update"
	CmdInventoryResourceReserve    = "cmd.inventory.resource.reserve"
	CmdPaymentTransactionAuthorize = "cmd.payment.transaction.authorize"
	CmdOrderManagementCreate       = "cmd.order.management.create"
	CmdInventoryResourceRelease    = "cmd.inventory.resource.release"
	// CmdOrderManagementCancel and CmdPaymentVoid are the saga's compensation commands for a
	// late success reply after the saga TIMED_OUT (an order was created, a payment authorised);
	// EvtOrderManagementCancelled and EvtPaymentVoided are the providers' confirmations. The
	// saga does not consume the confirmations: a timed-out saga stays TIMED_OUT.
	CmdOrderManagementCancel = "cmd.order.management.cancel"
	// CmdOrderManagementHold stores the order of a checkout whose credit check was referred in
	// state held (TMF622); EvtOrderManagementHeld is the reply. CmdOrderManagementReview is the
	// operator's decision on that order (approve resumes it, reject rejects it) and
	// EvtOrderManagementReviewed the answer (docs/interfaces/order-management.json).
	CmdOrderManagementHold          = "cmd.order.management.hold"
	CmdOrderManagementReview        = "cmd.order.management.review"
	CmdPaymentVoid                  = "cmd.payment.void"
	CmdCartItemAdd                  = "cmd.cart.item.add"
	CmdCartItemRemove               = "cmd.cart.item.remove"
	CmdQualEligibilityCheck         = "cmd.qual.eligibility.check"
	CmdOrderCheckoutSubmit          = "cmd.order.checkout.submit"
	EvtPaymentTransactionAuthorized = "evt.payment.transaction.authorized"
	EvtPaymentTransactionDeclined   = "evt.payment.transaction.declined"
	EvtInventoryResourceReserved    = "evt.inventory.resource.reserved"
	EvtInventoryResourceFailed      = "evt.inventory.resource.failed"
	EvtInventoryResourceReleased    = "evt.inventory.resource.released"
	EvtOrderManagementCreated       = "evt.order.management.created"
	EvtOrderManagementCancelled     = "evt.order.management.cancelled"
	EvtOrderManagementHeld          = "evt.order.management.held"
	EvtOrderManagementReviewed      = "evt.order.management.reviewed"
	EvtOrderManagementCompleted     = "evt.order.management.completed"
	// EvtOrderManagementTerminationRequested is published by Order Management for a product order
	// whose items have action delete (a customer ends products, TMF622); Product Inventory,
	// Order Decomposition and Billing and Invoicing consume it (docs/interfaces/order-management.json).
	EvtOrderManagementTerminationRequested = "evt.order.management.termination.requested"
	EvtPaymentVoided                       = "evt.payment.voided"
	// EvtPaymentRefunded is Account Payment's notice that the payment of a cancelled product order
	// was refunded (docs/interfaces/billing.json).
	EvtPaymentRefunded = "evt.payment.refunded"
	// EvtQuoteAccepted is published by services/quote (transactional outbox, ex.domain.sales) when
	// a quote is accepted; docs/interfaces/quote.json.
	EvtQuoteAccepted = "evt.quote.accepted"
	// EvtBillIssued is published by services/billing-invoicing (transactional outbox,
	// ex.domain.billing) once per bill a bill run makes; services/customer-engagement tells the
	// customer. docs/interfaces/billing-invoicing.json.
	EvtBillIssued = "evt.bill.issued"
	// EvtOrderSagaStatusChanged is published by the checkout saga (pocv) on every
	// status or step transition, carrying the originating X-User-ID so the BFF
	// /ws/events hub can forward it to that user.
	EvtOrderSagaStatusChanged = "evt.order.saga.status.changed"
)
