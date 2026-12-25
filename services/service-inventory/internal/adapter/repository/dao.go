package repository

import "time"

// ServiceTable is a stored TMF638 service. (service_order_id, service_order_item_id) is unique:
// the event that creates the services is delivered at least once.
type ServiceTable struct {
	ID                 string `gorm:"primaryKey;type:uuid"`
	ServiceOrderID     string `gorm:"type:uuid;not null;uniqueIndex:idx_services_order_item"`
	ServiceOrderItemID string `gorm:"not null;uniqueIndex:idx_services_order_item"`
	ProductOrderID     string `gorm:"not null"`
	SagaID             string `gorm:"not null"`
	CustomerID         string `gorm:"not null"`
	SpecificationID    string `gorm:"not null"`
	State              string `gorm:"not null"`
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// TableName is the service table.
func (ServiceTable) TableName() string { return "services" }
