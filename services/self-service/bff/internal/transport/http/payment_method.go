package http

import (
	"encoding/json"
	"net/http"

	"tmf/pkg/paymenttoken"
)

// The checkout carries the customer's payment method as a provider token: the shop's browser
// obtains it from the provider's hosted capture (the card is typed into the provider's fields and
// never reaches this platform), and sends it as paymentDetails.token. The BFF checks its shape and
// forwards it to POCV, which keeps it until the PAYMENT step sends it to Account Payment and on to
// the gateway (docs/interfaces/external/payment-gateway.md). A raw card number is refused as a
// token, so nothing of the card travels on even if a client sends it by mistake.
//
// Refusal codes of a checkout (body field "code", HTTP 422).
const (
	codePaymentMethodRequired = "PAYMENT_METHOD_REQUIRED" // a cart with something to pay and no token
	codePaymentMethodInvalid  = "PAYMENT_METHOD_INVALID"  // a token that is not a provider token's shape
)

// checkoutPaymentMethod reads and checks the payment method token of a checkout body against the
// cart reply. It returns the token to forward: empty for a free cart (nothing to charge, so none is
// needed and one given is not forwarded). A token that is present must be well formed whatever the
// cart; an absent one is refused unless the cart is free (a total that is present and zero; a cart
// still being priced or without a total can still become a charge). When it refuses it has answered
// 422 and the caller must stop. The refusal never carries the token.
func checkoutPaymentMethod(w http.ResponseWriter, payload map[string]any, cart []byte) (string, bool) {
	token, present := "", false
	if details, ok := payload["paymentDetails"].(map[string]any); ok {
		switch v := details["token"].(type) {
		case string:
			token, present = v, v != ""
		case nil:
		default:
			// A token that is not a string (a number, an object) is not a token.
			writeCheckoutRefusal(w, http.StatusUnprocessableEntity, codePaymentMethodInvalid, "The payment method could not be used. Enter it again.")
			return "", false
		}
	}
	if present {
		if err := paymenttoken.Validate(token); err != nil {
			writeCheckoutRefusal(w, http.StatusUnprocessableEntity, codePaymentMethodInvalid, "The payment method could not be used. Enter it again.")
			return "", false
		}
	}
	if isFreeCart(cart) {
		return "", true
	}
	if !present {
		writeCheckoutRefusal(w, http.StatusUnprocessableEntity, codePaymentMethodRequired, "Add a payment method before placing your order.")
		return "", false
	}
	return token, true
}

// isFreeCart reports whether the cart reply has a total that is present and zero and is not still
// being priced: the one case where a checkout charges nothing.
func isFreeCart(cart []byte) bool {
	var c struct {
		Total  *float64 `json:"totalPriceAmount"`
		Status string   `json:"status"`
	}
	// A reply that does not decode cleanly is not free, whatever was read before the error: decoding
	// a string into the pointer leaves it allocated and zero, which would read as a free cart.
	if err := json.Unmarshal(cart, &c); err != nil {
		return false
	}
	return c.Total != nil && *c.Total == 0 && c.Status != "Pricing"
}
