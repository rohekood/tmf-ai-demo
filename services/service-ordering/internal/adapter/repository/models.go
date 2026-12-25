package repository

import (
	"encoding/json"
	"time"

	"tmf/services/service-ordering/internal/core/domain"
)

// OrderModel is the service_orders row.
type OrderModel struct {
	ID                 string `gorm:"primaryKey;type:uuid"`
	ExternalID         string
	OrderID            string
	SagaID             string
	CustomerID         string
	State              string
	Reason             string
	CancellationReason string
	CreatedAt          time.Time
	UpdatedAt          time.Time
	StartedAt          *time.Time
	CompletedAt        *time.Time
	CancelledAt        *time.Time
}

// TableName is the table of the model.
func (OrderModel) TableName() string { return "service_orders" }

func orderModel(o domain.Order) OrderModel {
	return OrderModel{
		ID: o.ID, ExternalID: o.ExternalID, OrderID: o.OrderID, SagaID: o.SagaID, CustomerID: o.CustomerID,
		State: o.State, Reason: o.Reason, CancellationReason: o.CancellationReason,
		CreatedAt: o.CreatedAt, UpdatedAt: o.UpdatedAt, StartedAt: o.StartedAt, CompletedAt: o.CompletedAt, CancelledAt: o.CancelledAt,
	}
}

func (m OrderModel) toDomain(items []domain.OrderItem) domain.Order {
	return domain.Order{
		ID: m.ID, ExternalID: m.ExternalID, OrderID: m.OrderID, SagaID: m.SagaID, CustomerID: m.CustomerID,
		State: m.State, Reason: m.Reason, CancellationReason: m.CancellationReason, Items: items,
		CreatedAt: m.CreatedAt.UTC(), UpdatedAt: m.UpdatedAt.UTC(),
		StartedAt: utc(m.StartedAt), CompletedAt: utc(m.CompletedAt), CancelledAt: utc(m.CancelledAt),
	}
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// OrderItemModel is the service_order_items row.
type OrderItemModel struct {
	ServiceOrderID     string `gorm:"primaryKey;type:uuid"`
	ItemID             string `gorm:"primaryKey"`
	Position           int
	Action             string
	ProductOrderItemID string
	OfferingID         string
	SpecificationID    string
	SpecificationType  string
	Characteristics    []byte `gorm:"type:jsonb"`
	Relationships      []byte `gorm:"type:jsonb"`
	State              string
}

// TableName is the table of the model.
func (OrderItemModel) TableName() string { return "service_order_items" }

type characteristicJSON struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type relationshipJSON struct {
	Type   string `json:"type"`
	ItemID string `json:"itemId"`
}

func itemModel(orderID string, position int, it domain.OrderItem) OrderItemModel {
	cs := make([]characteristicJSON, len(it.Characteristics))
	for i, c := range it.Characteristics {
		cs[i] = characteristicJSON(c)
	}
	rs := make([]relationshipJSON, len(it.Relationships))
	for i, r := range it.Relationships {
		rs[i] = relationshipJSON(r)
	}
	// Slices of plain strings: marshalling cannot fail.
	csJSON, _ := json.Marshal(cs)
	rsJSON, _ := json.Marshal(rs)
	return OrderItemModel{
		ServiceOrderID: orderID, ItemID: it.ID, Position: position, Action: it.Action,
		ProductOrderItemID: it.ProductOrderItemID, OfferingID: it.OfferingID, SpecificationID: it.SpecificationID,
		SpecificationType: it.SpecificationType, Characteristics: csJSON, Relationships: rsJSON, State: it.State,
	}
}

// toDomain returns the item, or an error when a stored characteristics or relationships document
// is not what itemModel writes (the column is jsonb, but nothing else constrains its shape).
func (m OrderItemModel) toDomain() (domain.OrderItem, error) {
	var cs []characteristicJSON
	var rs []relationshipJSON
	if err := json.Unmarshal(m.Characteristics, &cs); err != nil {
		return domain.OrderItem{}, err
	}
	if err := json.Unmarshal(m.Relationships, &rs); err != nil {
		return domain.OrderItem{}, err
	}
	it := domain.OrderItem{
		ID: m.ItemID, Action: m.Action, ProductOrderItemID: m.ProductOrderItemID, OfferingID: m.OfferingID,
		SpecificationID: m.SpecificationID, SpecificationType: m.SpecificationType, State: m.State,
	}
	for _, c := range cs {
		it.Characteristics = append(it.Characteristics, domain.Characteristic(c))
	}
	for _, r := range rs {
		it.Relationships = append(it.Relationships, domain.Relationship(r))
	}
	return it, nil
}
