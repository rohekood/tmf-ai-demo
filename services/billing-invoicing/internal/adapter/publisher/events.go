package publisher

import (
	"time"

	"tmf/services/billing-invoicing/internal/core/domain"
)

// billIssued is the payload of evt.bill.issued (docs/interfaces/billing-invoicing.json). Amounts
// are decimal strings with two fraction digits, never floats. It carries what a notification needs
// and nothing personal: the customer is the opaque id, there is no name, address or contact. There
// is no due date: the service has no payment terms, so none is invented.
type billIssued struct {
	BillID string `json:"billId"`
	// BillingAccountID and CustomerID are the same value: Account Payment keeps one billing
	// account per customer and Rating names it by the customer id (ARCHITECTURE.md section 2).
	BillingAccountID string `json:"billingAccountId"`
	CustomerID       string `json:"customerId"`
	Period           string `json:"period"`
	Currency         string `json:"currency"`
	Gross            string `json:"gross"`
	AmountDue        string `json:"amountDue"`
	BillDate         string `json:"billDate"`
}

func toBillIssued(b domain.Bill) billIssued {
	return billIssued{
		BillID: b.ID, BillingAccountID: b.BillingAccountID, CustomerID: b.BillingAccountID, Period: b.Period,
		Currency: b.Currency, Gross: domain.FormatMinor(b.Gross), AmountDue: domain.FormatMinor(b.AmountDue()),
		BillDate: b.BillDate.UTC().Format(time.RFC3339),
	}
}
