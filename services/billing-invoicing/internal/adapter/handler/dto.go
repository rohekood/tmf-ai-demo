package handler

import (
	"encoding/json"
	"strconv"
	"time"

	"tmf/services/billing-invoicing/internal/core/domain"
)

type ref struct {
	ID           string `json:"id"`
	Href         string `json:"href,omitempty"`
	ReferredType string `json:"@referredType"`
}

// money is a TMF Money: the amount as a decimal number (never a float) in its currency.
type money struct {
	Unit  string      `json:"unit"`
	Value json.Number `json:"value"`
}

type tax struct {
	TaxCategory string      `json:"taxCategory"`
	TaxRate     json.Number `json:"taxRate"`
	TaxAmount   money       `json:"taxAmount"`
	// TaxableAmount is the net amount the rate was applied to (an addition to TMF678's TaxItem).
	TaxableAmount money `json:"taxableAmount"`
}

type period struct {
	StartDateTime string `json:"startDateTime"`
	EndDateTime   string `json:"endDateTime"`
}

type characteristic struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type lineTax struct {
	TaxRate   json.Number `json:"taxRate"`
	TaxAmount money       `json:"taxAmount"`
}

// lineDTO is a line of a bill: the TMF678 AppliedCustomerBillingRate Rating recorded, billed. Its id
// is the id of the charge in Rating. type is recurring or oneTime (the install fee, a separate line).
type lineDTO struct {
	ID                string    `json:"id"`
	Type              string    `json:"type"`
	Date              string    `json:"date"`
	IsBilled          bool      `json:"isBilled"`
	Description       string    `json:"description"`
	TaxExcludedAmount money     `json:"taxExcludedAmount"`
	TaxIncludedAmount money     `json:"taxIncludedAmount"`
	AppliedTax        []lineTax `json:"appliedTax"`
	// PaidAtCheckoutAmount is the part of the gross checkout already collected (an addition to
	// TMF678): the whole gross of a recurring line, zero for the one-time fee.
	PaidAtCheckoutAmount money            `json:"paidAtCheckoutAmount"`
	Bill                 ref              `json:"bill"`
	Characteristic       []characteristic `json:"characteristic"`
	AtType               string           `json:"@type"`
}

// billDTO is a TMF678 CustomerBill. billingAccount.id is the id Rating uses for the account (the
// customer id).
type billDTO struct {
	ID                string `json:"id"`
	Href              string `json:"href"`
	BillDate          string `json:"billDate"`
	LastUpdate        string `json:"lastUpdate"`
	Category          string `json:"category"`
	State             string `json:"state"`
	BillingPeriod     period `json:"billingPeriod"`
	AmountDue         money  `json:"amountDue"`
	RemainingAmount   money  `json:"remainingAmount"`
	TaxExcludedAmount money  `json:"taxExcludedAmount"`
	TaxIncludedAmount money  `json:"taxIncludedAmount"`
	// PaidAtCheckoutAmount is the part of taxIncludedAmount checkout already collected (an
	// addition to TMF678); amountDue and remainingAmount are the rest.
	PaidAtCheckoutAmount       money     `json:"paidAtCheckoutAmount"`
	TaxItem                    []tax     `json:"taxItem"`
	BillingAccount             ref       `json:"billingAccount"`
	AppliedCustomerBillingRate []lineDTO `json:"appliedCustomerBillingRate"`
	AtType                     string    `json:"@type"`
}

type heldDTO struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// billRunDTO is the answer of a bill run: what it did, the bills of the period and the charges it
// held back (a charge whose VAT rate is unknown is never billed on a guess).
type billRunDTO struct {
	BillingAccount ref       `json:"billingAccount"`
	Period         string    `json:"period"`
	State          string    `json:"state"`
	CustomerBill   []billDTO `json:"customerBill"`
	HeldCharge     []heldDTO `json:"heldCharge"`
	AtType         string    `json:"@type"`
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

func fromBill(b domain.Bill) billDTO {
	lines := make([]lineDTO, len(b.Lines))
	for i, l := range b.Lines {
		lines[i] = lineDTO{
			ID: l.ChargeID, Type: l.Type, Date: l.RatedAt.Format(time.RFC3339), IsBilled: true, Description: l.Description,
			TaxExcludedAmount:    decimal(l.Net, b.Currency),
			TaxIncludedAmount:    decimal(l.Gross, b.Currency),
			PaidAtCheckoutAmount: decimal(l.Prepaid, b.Currency),
			AppliedTax:           []lineTax{{TaxRate: json.Number(l.TaxRate), TaxAmount: decimal(l.Tax, b.Currency)}},
			Bill:                 ref{ID: b.ID, Href: BillPath + "/" + b.ID, ReferredType: "CustomerBill"},
			Characteristic: []characteristic{
				{Name: "orderId", Value: l.OrderID},
				{Name: "itemId", Value: l.ItemID},
				{Name: "offeringId", Value: l.OfferingID},
				{Name: "quantity", Value: strconv.FormatInt(l.Quantity, 10)},
			},
			AtType: "AppliedCustomerBillingRate",
		}
	}
	items := b.TaxItems()
	taxItems := make([]tax, len(items))
	for i, ti := range items {
		taxItems[i] = tax{TaxCategory: "VAT", TaxRate: json.Number(ti.Rate), TaxAmount: decimal(ti.Tax, b.Currency),
			TaxableAmount: decimal(ti.Taxable, b.Currency)}
	}
	return billDTO{
		ID: b.ID, Href: BillPath + "/" + b.ID, BillDate: b.BillDate.Format(time.RFC3339),
		LastUpdate: b.BillDate.Format(time.RFC3339), Category: "normal", State: b.State,
		BillingPeriod:              period{StartDateTime: b.PeriodStart.Format(time.RFC3339), EndDateTime: b.PeriodEnd.Format(time.RFC3339)},
		AmountDue:                  decimal(b.AmountDue(), b.Currency),
		RemainingAmount:            decimal(b.AmountDue(), b.Currency),
		PaidAtCheckoutAmount:       decimal(b.Prepaid, b.Currency),
		TaxExcludedAmount:          decimal(b.Net, b.Currency),
		TaxIncludedAmount:          decimal(b.Gross, b.Currency),
		TaxItem:                    taxItems,
		BillingAccount:             ref{ID: b.BillingAccountID, ReferredType: "BillingAccount"},
		AppliedCustomerBillingRate: lines,
		AtType:                     "CustomerBill",
	}
}

func fromRun(accountID string, r domain.BillRunResult) billRunDTO {
	bills := make([]billDTO, len(r.Bills))
	for i, b := range r.Bills {
		bills[i] = fromBill(b)
	}
	held := make([]heldDTO, len(r.Held))
	for i, h := range r.Held {
		held[i] = heldDTO{ID: h.ChargeID, Reason: h.Reason}
	}
	return billRunDTO{
		BillingAccount: ref{ID: accountID, ReferredType: "BillingAccount"}, Period: r.Period, State: r.State,
		CustomerBill: bills, HeldCharge: held, AtType: "BillRun",
	}
}
