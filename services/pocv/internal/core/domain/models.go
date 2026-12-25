package domain

// Commands
type SubmitOrderCommand struct {
	// SagaID is the saga identifier issued by the BFF; POCV adopts it so the
	// caller can query the saga by the id it already holds. Optional.
	SagaID     string         `json:"sagaId,omitempty"`
	CartID     string         `json:"cartId"`
	CustomerID string         `json:"customerId"`
	Items      []OrderItemDTO `json:"items"`
	// CreditReferral is set by the BFF when its credit pre-check was referred: the checkout is not
	// refused but its order is held for review (docs/design/04_order_capture_saga.md s.7). It can
	// only add a hold, never remove one.
	CreditReferral *CreditReferral `json:"creditReferral,omitempty"`
}

// CreditReferral is Credit Check's referral of a checkout: the reason codes of the decision.
type CreditReferral struct {
	Reasons []string `json:"reasons"`
}

type OrderItemDTO struct {
	ProductOfferingID string  `json:"productOfferingId"`
	Quantity          int     `json:"quantity"`
	Price             float64 `json:"price"`
}

// Integration Commands (emitted by Saga)
type ReserveInventoryCommand struct {
	OrderID string         `json:"orderId"`
	Items   []OrderItemDTO `json:"items"`
}
