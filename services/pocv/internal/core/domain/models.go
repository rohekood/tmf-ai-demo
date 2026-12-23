package domain

// Commands
type SubmitOrderCommand struct {
	// SagaID is the saga identifier issued by the BFF; POCV adopts it so the
	// caller can query the saga by the id it already holds. Optional.
	SagaID     string         `json:"sagaId,omitempty"`
	CartID     string         `json:"cartId"`
	CustomerID string         `json:"customerId"`
	Items      []OrderItemDTO `json:"items"`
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
