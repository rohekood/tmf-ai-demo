package rabbitmq

// Query Topics
const (
	QueryInventoryResourceCapacity  = "query.inventory.resource.capacity"
	QueryGISGeographyCheck          = "query.gis.geography.check"
	QueryCartGet                    = "query.cart.get"
	EvtCartSessionUpdated           = "evt.cart.session.updated"
	EvtCartSessionPriced            = "evt.cart.session.priced"
	CmdCartPriceUpdate              = "cmd.cart.price.update"
	CmdInventoryResourceReserve     = "cmd.inventory.resource.reserve"
	CmdPaymentTransactionAuthorize  = "cmd.payment.transaction.authorize"
	CmdOrderManagementCreate        = "cmd.order.management.create"
	CmdInventoryResourceRelease     = "cmd.inventory.resource.release"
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
	// EvtOrderSagaStatusChanged is published by the checkout saga (pocv) on every
	// status or step transition, carrying the originating X-User-ID so the BFF
	// /ws/events hub can forward it to that user.
	EvtOrderSagaStatusChanged = "evt.order.saga.status.changed"
)
