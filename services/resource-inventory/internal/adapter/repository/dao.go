package repository

import "time"

// ResourceTable is a stored TMF639 resource. (resource_order_id, resource_order_item_id) is unique:
// the events that create and retire the resources are delivered at least once.
type ResourceTable struct {
	ID                  string `gorm:"primaryKey;type:uuid"`
	ResourceOrderID     string `gorm:"type:uuid;not null;uniqueIndex:idx_resources_order_item"`
	ResourceOrderItemID string `gorm:"not null;uniqueIndex:idx_resources_order_item"`
	ExternalID          string `gorm:"not null"`
	PoolResourceID      string `gorm:"not null"`
	Name                string `gorm:"not null"`
	SpecificationID     string `gorm:"not null"`
	State               string `gorm:"not null"`
	RetiredAt           *time.Time
	CreatedAt           time.Time
	UpdatedAt           time.Time
}

// TableName is the resource table.
func (ResourceTable) TableName() string { return "resources" }
