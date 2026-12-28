package handler

import (
	"time"

	"tmf/services/customer-engagement/internal/core/domain"
)

const (
	senderID = "tmf-customer-engagement"
	rfc3339  = time.RFC3339
)

type partyRef struct {
	ID           string `json:"id"`
	Role         string `json:"role,omitempty"`
	ReferredType string `json:"@referredType"`
}

type characteristic struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// messageDTO is a TMF681 CommunicationMessage. The receiver is the opaque customer id only.
type messageDTO struct {
	ID             string           `json:"id"`
	Href           string           `json:"href"`
	Type           string           `json:"type"`
	MessageType    string           `json:"messageType"`
	State          string           `json:"state"`
	Subject        string           `json:"subject"`
	Content        string           `json:"content"`
	Receiver       []partyRef       `json:"receiver"`
	Sender         partyRef         `json:"sender"`
	Characteristic []characteristic `json:"characteristic"`
	SendTime       *string          `json:"sendTime,omitempty"`
	CreatedDate    string           `json:"createdDate"`
	AtType         string           `json:"@type"`
}

func fromMessage(m domain.Message) messageDTO {
	dto := messageDTO{
		ID: m.ID, Href: MessagePath + "/" + m.ID, Type: m.Type, MessageType: m.ChannelType, State: m.State,
		Subject: m.Subject, Content: m.Content,
		Receiver:       []partyRef{{ID: m.CustomerID, Role: "customer", ReferredType: "Customer"}},
		Sender:         partyRef{ID: senderID, ReferredType: "Organization"},
		Characteristic: []characteristic{},
		CreatedDate:    m.CreatedAt.Format(rfc3339), AtType: "CommunicationMessage",
	}
	if m.OrderID != "" {
		dto.Characteristic = append(dto.Characteristic, characteristic{Name: "orderId", Value: m.OrderID})
	}
	if m.BillID != "" {
		dto.Characteristic = append(dto.Characteristic, characteristic{Name: "billId", Value: m.BillID})
	}
	if m.SendTime != nil {
		s := m.SendTime.Format(rfc3339)
		dto.SendTime = &s
	}
	return dto
}

type balanceDTO struct {
	Amount int64  `json:"amount"`
	Unit   string `json:"unit"`
}

// accountDTO is a TMF658 LoyaltyAccount with its points balance.
type accountDTO struct {
	ID           string     `json:"id"`
	Href         string     `json:"href"`
	Status       string     `json:"status"`
	RelatedParty []partyRef `json:"relatedParty"`
	Balance      balanceDTO `json:"balance"`
	CreatedDate  string     `json:"createdDate"`
	UpdatedDate  string     `json:"lastUpdate"`
	AtType       string     `json:"@type"`
}

func fromAccount(a domain.LoyaltyAccount) accountDTO {
	return accountDTO{
		ID: a.ID, Href: AccountPath + "/" + a.ID, Status: "active",
		RelatedParty: []partyRef{{ID: a.CustomerID, Role: "customer", ReferredType: "Customer"}},
		Balance:      balanceDTO{Amount: a.Balance, Unit: "point"},
		CreatedDate:  a.CreatedAt.Format(rfc3339), UpdatedDate: a.UpdatedAt.Format(rfc3339), AtType: "LoyaltyAccount",
	}
}

// transactionDTO is a TMF658 LoyaltyTransaction: one entry of the customer's points ledger. The
// points are signed (negative for a reversal, redemption or expiry); orderId and reference are
// characteristics, expirationDate is set on an accrual whose points can expire.
type transactionDTO struct {
	ID              string           `json:"id"`
	Href            string           `json:"href"`
	TransactionType string           `json:"transactionType"`
	Points          balanceDTO       `json:"points"`
	RelatedParty    []partyRef       `json:"relatedParty"`
	Characteristic  []characteristic `json:"characteristic"`
	ExpirationDate  *string          `json:"expirationDate,omitempty"`
	Date            string           `json:"date"`
	AtType          string           `json:"@type"`
}

func fromTransaction(t domain.Transaction) transactionDTO {
	dto := transactionDTO{
		ID: t.ID, Href: TransactionPath + "/" + t.ID, TransactionType: t.Type,
		Points:         balanceDTO{Amount: t.Points, Unit: "point"},
		RelatedParty:   []partyRef{{ID: t.CustomerID, Role: "customer", ReferredType: "Customer"}},
		Characteristic: []characteristic{},
		Date:           t.CreatedAt.Format(rfc3339), AtType: "LoyaltyTransaction",
	}
	if t.OrderID != "" {
		dto.Characteristic = append(dto.Characteristic, characteristic{Name: "orderId", Value: t.OrderID})
	}
	if t.Reference != "" {
		dto.Characteristic = append(dto.Characteristic, characteristic{Name: "reference", Value: t.Reference})
	}
	if t.ExpiresAt != nil {
		e := t.ExpiresAt.Format(rfc3339)
		dto.ExpirationDate = &e
	}
	return dto
}
