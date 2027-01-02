package publisher

import (
	"encoding/json"
	"strconv"
	"time"

	"tmf/services/rating/internal/core/domain"
)

// RoutingKeyChargeCreated is the routing key of the charge-created event, published to
// ExchangeBilling (docs/interfaces/billing.json). It follows evt.<domain>.<entity>.<action>. Its
// body is a TMF678 AppliedCustomerBillingRate resource in the project's event envelope (the
// resource under a named key, as the other services' events do); it is not TMF678's notification
// envelope (eventId, eventType, event), which the project's events do not use.
const (
	RoutingKeyChargeCreated = "evt.billing.charge.created"
	// RoutingKeyChargeReversed announces a charge reversed because its order was cancelled: the
	// same resource as the created event, with the reversedAt characteristic.
	RoutingKeyChargeReversed = "evt.billing.charge.reversed"
	ExchangeBilling          = "ex.domain.billing"

	// chargePath is the read API's collection (the handler package's ChargePath): href is the
	// charge's address there.
	chargePath = "/tmf-api/customerBillManagement/v4/appliedCustomerBillingRate"
)

// chargeCreated is the payload of evt.billing.charge.created: the same AppliedCustomerBillingRate
// the read API returns for the charge, minus what Rating does not know (appliedTax is kept;
// product and bill are left out: a charge names its offering in a characteristic, and a new
// charge is on no bill). Amounts are Money with a decimal value, never floats. The body is not
// free of personal data: billingAccount.id is the account uuid, or the customer id (personal data,
// D7 in docs/architecture/PERSONAL_DATA.md) when no account lookup is configured, and the outbox headers carry the acting user. Fields that
// do not apply to the charge's kind are left out of the characteristics.
type chargeCreated struct {
	Rate rate `json:"appliedCustomerBillingRate"`
}

type rate struct {
	ID                string           `json:"id"`
	Href              string           `json:"href"`
	AtType            string           `json:"@type"`
	Type              string           `json:"type"`
	Date              string           `json:"date"`
	IsBilled          bool             `json:"isBilled"`
	Description       string           `json:"description"`
	TaxExcludedAmount money            `json:"taxExcludedAmount"`
	TaxIncludedAmount money            `json:"taxIncludedAmount"`
	AppliedTax        []tax            `json:"appliedTax"`
	BillingAccount    ref              `json:"billingAccount"`
	Characteristic    []characteristic `json:"characteristic"`
}

// money is a TMF Money.
type money struct {
	Unit  string      `json:"unit"`
	Value json.Number `json:"value"`
}

type tax struct {
	TaxRate   json.Number `json:"taxRate"`
	TaxAmount money       `json:"taxAmount"`
}

// ref is a TMF BillingAccountRef: the TMF666 account's id and href in Account Payment.
type ref struct {
	ID           string `json:"id"`
	Href         string `json:"href,omitempty"`
	ReferredType string `json:"@referredType"`
}

// accountPath is Account Payment's TMF666 billing account collection: the href of an account.
const accountPath = "/tmf-api/accountManagement/v4/billingAccount"

// accountRef names the charge's account by its id and href. A charge whose account is unknown (no
// account lookup configured) names the customer id, without an href, as before.
func accountRef(c domain.Charge) ref {
	if c.AccountID == "" {
		return ref{ID: c.CustomerID, ReferredType: "BillingAccount"}
	}
	return ref{ID: c.AccountID, Href: accountPath + "/" + c.AccountID, ReferredType: "BillingAccount"}
}

type characteristic struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func toChargeCreated(c domain.Charge) chargeCreated {
	r := rate{
		ID: c.ID, Href: chargePath + "/" + c.ID, AtType: "AppliedCustomerBillingRate", Type: c.Type,
		Date: c.RatedAt.UTC().Format(time.RFC3339), Description: "order " + c.OrderID + " item " + c.ItemKey,
		TaxExcludedAmount: amount(c.Net, c.Currency), TaxIncludedAmount: amount(c.Gross, c.Currency),
		AppliedTax:     []tax{{TaxRate: json.Number(c.TaxRate), TaxAmount: amount(c.Tax, c.Currency)}},
		BillingAccount: accountRef(c),
		Characteristic: []characteristic{
			{Name: "orderId", Value: c.OrderID},
			{Name: "itemId", Value: c.ItemKey},
			{Name: "offeringId", Value: c.OfferingID},
			{Name: "quantity", Value: strconv.FormatInt(c.Quantity, 10)},
		},
	}
	if c.Type == domain.TypeUsage {
		r.Description = "usage " + c.UsageID
		r.Characteristic = []characteristic{
			{Name: "usageId", Value: c.UsageID},
			{Name: "usageType", Value: c.UsageType},
			{Name: "usageDate", Value: c.UsageDate.UTC().Format(time.RFC3339Nano)},
			{Name: "offeringId", Value: c.OfferingID},
			{Name: "quantity", Value: strconv.FormatInt(c.Quantity, 10)},
		}
	}
	if !c.ReversedAt.IsZero() {
		r.Characteristic = append(r.Characteristic, characteristic{Name: "reversedAt", Value: c.ReversedAt.UTC().Format(time.RFC3339)})
	}
	return chargeCreated{Rate: r}
}

func amount(minor int64, currency string) money {
	return money{Unit: currency, Value: json.Number(decimal(minor))}
}

// decimal renders cents as a decimal string with two fraction digits (amounts are never negative).
func decimal(minor int64) string {
	frac := strconv.FormatInt(minor%100, 10)
	if len(frac) < 2 {
		frac = "0" + frac
	}
	return strconv.FormatInt(minor/100, 10) + "." + frac
}
