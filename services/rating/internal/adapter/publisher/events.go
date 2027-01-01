package publisher

import (
	"strconv"
	"time"

	"tmf/services/rating/internal/core/domain"
)

// RoutingKeyChargeCreated is the routing key of the charge-created event, published to
// ExchangeBilling (docs/interfaces/billing.json). It follows evt.<domain>.<entity>.<action> and
// is TMF678's AppliedCustomerBillingRateCreateEvent in the project's naming.
const (
	RoutingKeyChargeCreated = "evt.billing.charge.created"
	ExchangeBilling         = "ex.domain.billing"
)

// chargeCreated is the payload of evt.billing.charge.created. Amounts are decimal strings with two
// fraction digits, never floats. It carries what a consumer needs to pick the charge up and
// nothing personal: the customer is the opaque id. Fields that do not apply to the charge's kind
// (an order for a usage charge, a usage record for an order charge) are left out.
type chargeCreated struct {
	ChargeID string `json:"chargeId"`
	// BillingAccountID and CustomerID are the same value: Account Payment keeps one billing account
	// per customer and Rating names it by the customer id.
	BillingAccountID string `json:"billingAccountId"`
	CustomerID       string `json:"customerId"`
	Type             string `json:"type"`
	OfferingID       string `json:"offeringId,omitempty"`
	OrderID          string `json:"orderId,omitempty"`
	ItemKey          string `json:"itemKey,omitempty"`
	UsageID          string `json:"usageId,omitempty"`
	UsageType        string `json:"usageType,omitempty"`
	Quantity         int64  `json:"quantity"`
	Currency         string `json:"currency"`
	Net              string `json:"net"`
	TaxRate          string `json:"taxRate"`
	Tax              string `json:"tax"`
	Gross            string `json:"gross"`
	RatedAt          string `json:"ratedAt"`
}

func toChargeCreated(c domain.Charge) chargeCreated {
	return chargeCreated{
		ChargeID: c.ID, BillingAccountID: c.CustomerID, CustomerID: c.CustomerID, Type: c.Type,
		OfferingID: c.OfferingID, OrderID: c.OrderID, ItemKey: c.ItemKey, UsageID: c.UsageID, UsageType: c.UsageType,
		Quantity: c.Quantity, Currency: c.Currency, Net: decimal(c.Net), TaxRate: c.TaxRate, Tax: decimal(c.Tax),
		Gross: decimal(c.Gross), RatedAt: c.RatedAt.UTC().Format(time.RFC3339),
	}
}

// decimal renders cents as a decimal string with two fraction digits (amounts are never negative).
func decimal(minor int64) string {
	frac := strconv.FormatInt(minor%100, 10)
	if len(frac) < 2 {
		frac = "0" + frac
	}
	return strconv.FormatInt(minor/100, 10) + "." + frac
}
