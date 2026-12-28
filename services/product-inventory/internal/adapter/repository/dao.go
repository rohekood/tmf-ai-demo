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
	// TerminationDate is set together with status terminated (a CHECK constraint).
	TerminationDate *time.Time
}

// TableName is the product table.
func (ProductTable) TableName() string { return "products" }
