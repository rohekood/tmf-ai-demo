package handler

import (
	"encoding/json"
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

// chargeDTO is a TMF678 AppliedCustomerBillingRate: the charge on the billing account of the
// customer (billingAccount.id is the customer id, Account Payment keeps one account per
// customer). type is the charge type, recurring or oneTime; taxExcludedAmount is the net,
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
	return chargeDTO{
		ID: c.ID, Href: ChargePath + "/" + c.ID, Type: c.Type, Date: c.RatedAt.Format(time.RFC3339), IsBilled: c.Billed,
		Description:       "order " + c.OrderID + " item " + c.ItemKey,
		TaxExcludedAmount: decimal(c.Net, c.Currency),
		TaxIncludedAmount: decimal(c.Gross, c.Currency),
		AppliedTax:        []tax{{TaxRate: json.Number(c.TaxRate), TaxAmount: decimal(c.Tax, c.Currency)}},
		BillingAccount:    ref{ID: c.CustomerID, ReferredType: "BillingAccount"},
		Characteristic: []characteristic{
			{Name: "orderId", Value: c.OrderID},
			{Name: "itemId", Value: c.ItemKey},
			{Name: "offeringId", Value: c.OfferingID},
			{Name: "quantity", Value: strconv.FormatInt(c.Quantity, 10)},
			{Name: "unitAmount", Value: string(decimal(c.UnitAmount, c.Currency).Value)},
		},
		AtType: "AppliedCustomerBillingRate",
	}
}
