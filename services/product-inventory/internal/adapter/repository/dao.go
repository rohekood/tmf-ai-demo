package repository

import "time"

// ProductTable is a stored TMF637 product. (order_id, order_item_id) is unique: the event that
// creates the products is delivered at least once.
type ProductTable struct {
	ID          string `gorm:"primaryKey;type:uuid"`
	OrderID     string `gorm:"type:uuid;not null;uniqueIndex:idx_products_order_item"`
	OrderItemID string `gorm:"not null;uniqueIndex:idx_products_order_item"`
	SagaID      string `gorm:"not null"`
	CustomerID  string `gorm:"not null"`
	OfferingID  string `gorm:"not null"`
	Quantity    int    `gorm:"not null"`
	Status      string `gorm:"not null"`
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// TableName is the product table.
func (ProductTable) TableName() string { return "products" }

// PendingOrderTable is a completed order whose products are still to be created.
type PendingOrderTable struct {
	OrderID   string `gorm:"primaryKey;type:uuid"`
	SagaID    string `gorm:"not null"`
	LastError string `gorm:"not null"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

// TableName is the pending order table.
func (PendingOrderTable) TableName() string { return "pending_orders" }
