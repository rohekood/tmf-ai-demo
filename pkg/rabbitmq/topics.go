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
	CmdOrderManagementCancel        = "cmd.order.management.cancel"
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
	EvtOrderManagementCompleted     = "evt.order.management.completed"
	EvtPaymentVoided                = "evt.payment.voided"
	// EvtQuoteAccepted is published by services/quote (transactional outbox, ex.domain.sales) when
	// a quote is accepted; docs/interfaces/quote.json.
	EvtQuoteAccepted = "evt.quote.accepted"
	// EvtOrderSagaStatusChanged is published by the checkout saga (pocv) on every
	// status or step transition, carrying the originating X-User-ID so the BFF
	// /ws/events hub can forward it to that user.
	EvtOrderSagaStatusChanged = "evt.order.saga.status.changed"
)
