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
	if m.AppointmentID != "" {
		dto.Characteristic = append(dto.Characteristic, characteristic{Name: "appointmentId", Value: m.AppointmentID})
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

// deadLetterDTO is a dead-lettered completed-order event as the operator sees it. The items are
// not shown: they are order data the operator does not need to decide.
type deadLetterDTO struct {
	OrderID        string  `json:"orderId"`
	CustomerID     string  `json:"customerId"`
	Reason         string  `json:"reason"`
	Detail         string  `json:"detail"`
	State          string  `json:"state"`
	DeadLetteredAt string  `json:"deadLetteredAt"`
	Replays        int     `json:"replays"`
	ReplayedAt     *string `json:"replayedAt,omitempty"`
}

func fromDeadLetter(d domain.DeadLetter) deadLetterDTO {
	dto := deadLetterDTO{
		OrderID: d.OrderID, CustomerID: d.CustomerID, Reason: d.Reason, Detail: d.Detail, State: d.State,
		DeadLetteredAt: d.DeadLetteredAt.Format(rfc3339), Replays: d.Replays,
	}
	if d.ReplayedAt != nil {
		s := d.ReplayedAt.Format(rfc3339)
		dto.ReplayedAt = &s
	}
	return dto
}

// replayDTO is the answer of a replay: the dead letter afterwards, whether this replay credited the
// order (false: it had accrued already) and the points credited.
type replayDTO struct {
	deadLetterDTO
	Credited bool  `json:"credited"`
	Points   int64 `json:"points"`
}

// replayRefusedDTO is the answer of a replay that still cannot credit the order: reason is one of
// unclassified_customer, unknown_vat, customer_lookup_failed, invalid_event.
type replayRefusedDTO struct {
	Code    string `json:"code"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}
