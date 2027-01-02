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
	// InstallationWaitSince is when the order started to wait for its installation (nil: it does not).
	InstallationWaitSince *time.Time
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
		AwaitingInstallationSince: utc(m.InstallationWaitSince),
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
	// TerminatesOrderID and TerminatesItemID name the service item a delete item takes down ('' on an add).
	TerminatesOrderID string
	TerminatesItemID  string
	Characteristics   []byte `gorm:"type:jsonb"`
	Relationships     []byte `gorm:"type:jsonb"`
	State             string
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
	m := OrderItemModel{
		ServiceOrderID: orderID, ItemID: it.ID, Position: position, Action: it.Action,
		ProductOrderItemID: it.ProductOrderItemID, OfferingID: it.OfferingID, SpecificationID: it.SpecificationID,
		SpecificationType: it.SpecificationType, Characteristics: csJSON, Relationships: rsJSON, State: it.State,
	}
	if it.Terminates != nil {
		m.TerminatesOrderID, m.TerminatesItemID = it.Terminates.OrderID, it.Terminates.ItemID
	}
	return m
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
	if m.TerminatesOrderID != "" {
		it.Terminates = &domain.Target{OrderID: m.TerminatesOrderID, ItemID: m.TerminatesItemID}
	}
	for _, c := range cs {
		it.Characteristics = append(it.Characteristics, domain.Characteristic(c))
	}
	for _, r := range rs {
		it.Relationships = append(it.Relationships, domain.Relationship(r))
	}
	return it, nil
}

// ResourceRequestModel is the resource_requests row.
type ResourceRequestModel struct {
	ExternalID     string `gorm:"primaryKey"`
	ServiceOrderID string `gorm:"type:uuid"`
	ItemID         string
	Specifications []byte `gorm:"type:jsonb"`
	State          string
	Reason         string
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// TableName is the table of the model.
func (ResourceRequestModel) TableName() string { return "resource_requests" }

func requestModel(r domain.ResourceRequest) ResourceRequestModel {
	// A slice of plain strings: marshalling cannot fail.
	specs, _ := json.Marshal(r.Specifications)
	return ResourceRequestModel{
		ExternalID: r.ExternalID, ServiceOrderID: r.ServiceOrderID, ItemID: r.ItemID, Specifications: specs,
		State: r.State, Reason: r.Reason, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

// toDomain returns the request, or an error when the stored specifications are not a json array of
// strings (the column is jsonb, but nothing else constrains its shape).
func (m ResourceRequestModel) toDomain() (domain.ResourceRequest, error) {
	var specs []string
	if err := json.Unmarshal(m.Specifications, &specs); err != nil {
		return domain.ResourceRequest{}, err
	}
	return domain.ResourceRequest{
		ExternalID: m.ExternalID, ServiceOrderID: m.ServiceOrderID, ItemID: m.ItemID, Specifications: specs,
		State: m.State, Reason: m.Reason, CreatedAt: m.CreatedAt.UTC(), UpdatedAt: m.UpdatedAt.UTC(),
	}, nil
}

// ProductCancelModel is the cancelled_product_orders row: a product order cancel that found no
// service order.
type ProductCancelModel struct {
	ExternalID  string `gorm:"primaryKey"`
	CancelledAt time.Time
}

// TableName is the table of the model.
func (ProductCancelModel) TableName() string { return "cancelled_product_orders" }

// ActivationModel is the activation_requests row.
type ActivationModel struct {
	ExternalID        string `gorm:"primaryKey"`
	ServiceOrderID    string `gorm:"type:uuid"`
	ItemID            string
	SagaID            string
	SpecificationID   string
	SpecificationType string
	State             string
	Reason            string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// TableName is the table of the model.
func (ActivationModel) TableName() string { return "activation_requests" }

func activationModel(a domain.Activation) ActivationModel {
	return ActivationModel{
		ExternalID: a.ExternalID, ServiceOrderID: a.ServiceOrderID, ItemID: a.ItemID, SagaID: a.SagaID,
		SpecificationID: a.SpecificationID, SpecificationType: a.SpecificationType,
		State: a.State, Reason: a.Reason, CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt,
	}
}

func (m ActivationModel) toDomain() domain.Activation {
	return domain.Activation{
		ExternalID: m.ExternalID, ServiceOrderID: m.ServiceOrderID, ItemID: m.ItemID, SagaID: m.SagaID,
		SpecificationID: m.SpecificationID, SpecificationType: m.SpecificationType,
		State: m.State, Reason: m.Reason, CreatedAt: m.CreatedAt.UTC(), UpdatedAt: m.UpdatedAt.UTC(),
	}
}

// CompensationModel is the activation_compensations row.
type CompensationModel struct {
	ExternalID           string `gorm:"primaryKey"`
	ActivationExternalID string
	ServiceOrderID       string `gorm:"type:uuid"`
	ItemID               string
	State                string
	Attempts             int
	Reason               string
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// TableName is the table of the model.
func (CompensationModel) TableName() string { return "activation_compensations" }

func (m CompensationModel) toDomain() domain.Compensation {
	return domain.Compensation{
		ExternalID: m.ExternalID, ActivationExternalID: m.ActivationExternalID, ServiceOrderID: m.ServiceOrderID, ItemID: m.ItemID,
		State: m.State, Attempts: m.Attempts, Reason: m.Reason, CreatedAt: m.CreatedAt.UTC(), UpdatedAt: m.UpdatedAt.UTC(),
	}
}
