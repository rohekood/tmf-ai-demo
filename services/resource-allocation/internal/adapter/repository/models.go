package repository

import (
	"time"

	"tmf/services/resource-allocation/internal/core/domain"
)

// SpecificationModel is the resource_specifications row.
type SpecificationModel struct {
	ID          string `gorm:"primaryKey"`
	Name        string
	Type        string `gorm:"column:resource_type"`
	Description string
}

// TableName is the table of the model.
func (SpecificationModel) TableName() string { return "resource_specifications" }

func (m SpecificationModel) toDomain() domain.Specification {
	return domain.Specification{ID: m.ID, Name: m.Name, Type: m.Type, Description: m.Description}
}

// PoolModel is a specification with the counts of its pool, as ListPools reads them.
type PoolModel struct {
	ID        string
	Name      string
	Type      string `gorm:"column:resource_type"`
	Total     int
	Allocated int
	Retired   int
}

func (m PoolModel) toDomain() domain.Pool {
	return domain.Pool{SpecificationID: m.ID, Name: m.Name, Type: m.Type, Total: m.Total, Allocated: m.Allocated, Retired: m.Retired}
}

// OrderModel is the resource_orders row.
type OrderModel struct {
	ID                 string `gorm:"primaryKey;type:uuid"`
	ExternalID         string
	State              string
	Reason             string
	CancellationReason string
	CreatedAt          time.Time
	UpdatedAt          time.Time
	CompletedAt        *time.Time
	CancelledAt        *time.Time
}

// TableName is the table of the model.
func (OrderModel) TableName() string { return "resource_orders" }

func orderModel(o domain.Order) OrderModel {
	return OrderModel{
		ID: o.ID, ExternalID: o.ExternalID, State: o.State, Reason: o.Reason, CancellationReason: o.CancellationReason,
		CreatedAt: o.CreatedAt, UpdatedAt: o.UpdatedAt, CompletedAt: o.CompletedAt, CancelledAt: o.CancelledAt,
	}
}

func (m OrderModel) toDomain(items []domain.OrderItem) domain.Order {
	return domain.Order{
		ID: m.ID, ExternalID: m.ExternalID, State: m.State, Reason: m.Reason, CancellationReason: m.CancellationReason,
		Items: items, CreatedAt: m.CreatedAt.UTC(), UpdatedAt: m.UpdatedAt.UTC(),
		CompletedAt: utc(m.CompletedAt), CancelledAt: utc(m.CancelledAt),
	}
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// OrderItemModel is the resource_order_items row.
type OrderItemModel struct {
	ID              string `gorm:"primaryKey;type:uuid"`
	ResourceOrderID string `gorm:"type:uuid"`
	Position        int
	ItemID          string
	Action          string
	// ResourceSpecificationID is the specification the item asks for.
	ResourceSpecificationID string
	State                   string
	Reason                  string
	// PoolItemID is the stand-in inventory's pool row the item holds (or held, once cancelled).
	PoolItemID *string `gorm:"type:uuid"`
	// ResourceRef and ResourceValue are the resource the network inventory reserved for the item
	// (its id and name), kept once the item is cancelled; nil until reserved.
	ResourceRef   *string
	ResourceValue *string
	// CancelledAt and CancellationReason are set when the item gave its resource back.
	CancelledAt        *time.Time
	CancellationReason string
}

// TableName is the table of the model.
func (OrderItemModel) TableName() string { return "resource_order_items" }

func (m OrderItemModel) toDomain() domain.OrderItem {
	it := domain.OrderItem{
		UID: m.ID, ID: m.ItemID, Action: m.Action, SpecificationID: m.ResourceSpecificationID,
		State: m.State, Reason: m.Reason,
	}
	if m.ResourceRef != nil {
		// SaveAllocation writes the two together.
		it.Resource = &domain.Allocation{ID: *m.ResourceRef, Value: *m.ResourceValue}
	}
	it.CancelledAt, it.CancellationReason = utc(m.CancelledAt), m.CancellationReason
	return it
}

// PoolItemModel is the pool_items row: one allocatable resource.
type PoolItemModel struct {
	ID                      string `gorm:"primaryKey;type:uuid"`
	ResourceSpecificationID string
	Value                   string
	AllocatedItemID         *string `gorm:"type:uuid"`
	AllocatedAt             *time.Time
	RetiredAt               *time.Time
}

func (m PoolItemModel) toDomain() domain.PoolResource {
	return domain.PoolResource{
		ID: m.ID, SpecificationID: m.ResourceSpecificationID, Value: m.Value,
		Allocated: m.AllocatedItemID != nil, RetiredAt: utc(m.RetiredAt),
	}
}

// TableName is the table of the model.
func (PoolItemModel) TableName() string { return "pool_items" }
