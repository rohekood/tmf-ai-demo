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
	// only add a hold, never remove one. Trust boundary: POCV cannot tell the BFF's referral from a
	// client's (encoding/json matches keys case-insensitively and the command carries no signature),
	// so the BFF builds the checkout command from an allow-list of fields and sets this only from
	// Credit Check's answer (services/self-service/bff order_handlers.go Checkout). Anything else that
	// can publish cmd.order.checkout.submit is trusted as the BFF is: broker access is the credential.
	CreditReferral *CreditReferral `json:"creditReferral,omitempty"`
	// PaymentMethodToken is the provider-issued token of the customer's payment method, from the
	// provider's hosted capture in the shop (docs/interfaces/external/payment-gateway.md s.11). The
	// BFF sets it from the checkout form after validating it (tmf/pkg/paymenttoken); a free cart
	// needs none. It is sensitive: never logged except masked (paymenttoken.Mask).
	PaymentMethodToken string `json:"paymentMethodToken,omitempty"`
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
