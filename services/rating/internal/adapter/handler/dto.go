package handler

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"tmf/services/rating/internal/core/domain"
)

type ref struct {
	ID           string `json:"id"`
	Href         string `json:"href,omitempty"`
	ReferredType string `json:"@referredType"`
}

// money is a TMF Money: the amount as a decimal number (never a float, so 0.1 + 0.2 shows as
// 0.30) in its currency.
type money struct {
	Unit  string      `json:"unit"`
	Value json.Number `json:"value"`
}

type tax struct {
	TaxRate   json.Number `json:"taxRate"`
	TaxAmount money       `json:"taxAmount"`
}

type characteristic struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// chargeDTO is a TMF678 AppliedCustomerBillingRate: the charge on the customer's billing account
// (billingAccount is a TMF666 BillingAccountRef: the account's id and href in Account Payment; the
// customer id only for a customer whose account Rating cannot name). type is the charge type, recurring or oneTime; taxExcludedAmount is the net,
// taxIncludedAmount the gross.
type chargeDTO struct {
	ID                string           `json:"id"`
	Href              string           `json:"href"`
	Type              string           `json:"type"`
	Date              string           `json:"date"`
	IsBilled          bool             `json:"isBilled"`
	Description       string           `json:"description"`
	TaxExcludedAmount money            `json:"taxExcludedAmount"`
	TaxIncludedAmount money            `json:"taxIncludedAmount"`
	AppliedTax        []tax            `json:"appliedTax"`
	BillingAccount    ref              `json:"billingAccount"`
	Characteristic    []characteristic `json:"characteristic"`
	AtType            string           `json:"@type"`
}

// accountPath is Account Payment's TMF666 billing account collection: the href of an account.
const accountPath = "/tmf-api/accountManagement/v4/billingAccount"

// accountRef is the charge's TMF666 BillingAccountRef. A charge whose account is unknown (no
// account lookup configured, or a customer without an account) names the customer id, as before.
func accountRef(c domain.Charge) ref {
	if c.AccountID == "" {
		return ref{ID: c.CustomerID, ReferredType: "BillingAccount"}
	}
	return ref{ID: c.AccountID, Href: accountPath + "/" + c.AccountID, ReferredType: "BillingAccount"}
}

// decimal formats an amount in cents as a decimal with two fraction digits.
func decimal(minor int64, currency string) money {
	return money{Unit: currency, Value: json.Number(strconv.FormatInt(minor/100, 10) + "." + pad2(minor%100))}
}

func pad2(n int64) string {
	if n < 10 {
		return "0" + strconv.FormatInt(n, 10)
	}
	return strconv.FormatInt(n, 10)
}

func fromCharge(c domain.Charge) chargeDTO {
	d := chargeDTO{
		ID: c.ID, Href: ChargePath + "/" + c.ID, Type: c.Type, Date: c.RatedAt.Format(time.RFC3339), IsBilled: c.Billed,
		Description:       "order " + c.OrderID + " item " + c.ItemKey,
		TaxExcludedAmount: decimal(c.Net, c.Currency),
		TaxIncludedAmount: decimal(c.Gross, c.Currency),
		AppliedTax:        []tax{{TaxRate: json.Number(c.TaxRate), TaxAmount: decimal(c.Tax, c.Currency)}},
		BillingAccount:    accountRef(c),
		Characteristic: []characteristic{
			{Name: "orderId", Value: c.OrderID},
			{Name: "itemId", Value: c.ItemKey},
			{Name: "offeringId", Value: c.OfferingID},
			{Name: "quantity", Value: strconv.FormatInt(c.Quantity, 10)},
			{Name: "unitAmount", Value: string(decimal(c.UnitAmount, c.Currency).Value)},
		},
		AtType: "AppliedCustomerBillingRate",
	}
	if c.Type == domain.TypeUsage {
		// A usage charge has no order and no unit amount (Pricing priced the whole quantity).
		d.Description = "usage " + c.UsageID
		d.Characteristic = []characteristic{
			{Name: "usageId", Value: c.UsageID},
			{Name: "usageType", Value: c.UsageType},
			{Name: "usageDate", Value: c.UsageDate.Format(time.RFC3339Nano)},
			{Name: "offeringId", Value: c.OfferingID},
			{Name: "quantity", Value: strconv.FormatInt(c.Quantity, 10)},
		}
	}
	if !c.ReversedAt.IsZero() {
		// The order was cancelled: the charge stays as it was rated, and this says it is reversed.
		d.Characteristic = append(d.Characteristic, characteristic{Name: "reversedAt", Value: c.ReversedAt.UTC().Format(time.RFC3339)})
	}
	return d
}

// usageDTO is the usage record a usage source posts: a TMF635 Usage reduced to what rating needs.
// billingAccount.id is the customer id (one account per customer), productOffering.id the offering
// whose usage price applies, quantity a whole number of the usage type's unit.
type usageDTO struct {
	ID              string `json:"id"`
	UsageDate       string `json:"usageDate"`
	UsageType       string `json:"usageType"`
	Quantity        int64  `json:"quantity"`
	BillingAccount  ref    `json:"billingAccount"`
	ProductOffering ref    `json:"productOffering"`
}

func (u usageDTO) record() (domain.UsageRecord, error) {
	date, err := time.Parse(time.RFC3339, u.UsageDate)
	if err != nil {
		return domain.UsageRecord{}, fmt.Errorf("%w: usageDate must be an RFC 3339 timestamp", domain.ErrInvalidUsage)
	}
	return domain.UsageRecord{
		ID: u.ID, CustomerID: u.BillingAccount.ID, OfferingID: u.ProductOffering.ID,
		Type: u.UsageType, Quantity: u.Quantity, Date: date,
	}, nil
}
