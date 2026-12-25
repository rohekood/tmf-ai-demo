package repository

import (
	"time"

	"tmf/services/service-catalog/internal/core/domain"
)

// SpecificationModel is the service_specifications row.
type SpecificationModel struct {
	ID              string `gorm:"primaryKey"`
	Name            string
	Description     string
	Version         string
	SpecType        string
	LifecycleStatus string
	IsBundle        bool
	ValidForStart   *time.Time
	ValidForEnd     *time.Time
	Characteristics []CharacteristicJSON `gorm:"type:jsonb;serializer:json"`
	LastUpdate      time.Time
	CreatedAt       time.Time
}

// TableName is the table of the model.
func (SpecificationModel) TableName() string { return "service_specifications" }

// CharacteristicJSON is a serviceSpecCharacteristic as stored in the characteristics column.
type CharacteristicJSON struct {
	Name         string `json:"name"`
	Description  string `json:"description"`
	ValueType    string `json:"valueType"`
	Configurable bool   `json:"configurable"`
}

// RelationshipModel is a service_specification_relationships row: Position keeps the order the
// client sent the relationships in.
type RelationshipModel struct {
	SourceID         string `gorm:"primaryKey"`
	Position         int    `gorm:"primaryKey;autoIncrement:false"`
	TargetID         string
	Name             string
	RelationshipType string
	Role             string
}

// TableName is the table of the model.
func (RelationshipModel) TableName() string { return "service_specification_relationships" }

// OfferingModel is a service_specification_offerings row: the link of a product offering to the
// specification that is its service. offering_id is the primary key, so an offering is linked to
// one specification at most.
type OfferingModel struct {
	OfferingID string `gorm:"primaryKey"`
	SpecID     string
	Position   int
}

// TableName is the table of the model.
func (OfferingModel) TableName() string { return "service_specification_offerings" }

func offeringModels(s *domain.ServiceSpecification) []OfferingModel {
	out := make([]OfferingModel, len(s.ProductOfferings))
	for i, id := range s.ProductOfferings {
		out[i] = OfferingModel{OfferingID: id, SpecID: s.ID, Position: i}
	}
	return out
}

func fromDomain(s *domain.ServiceSpecification) SpecificationModel {
	chars := make([]CharacteristicJSON, len(s.Characteristics))
	for i, c := range s.Characteristics {
		chars[i] = CharacteristicJSON(c)
	}
	return SpecificationModel{
		ID: s.ID, Name: s.Name, Description: s.Description, Version: s.Version, SpecType: s.Type,
		LifecycleStatus: s.LifecycleStatus, IsBundle: s.IsBundle,
		ValidForStart: s.ValidFor.StartDateTime, ValidForEnd: s.ValidFor.EndDateTime,
		Characteristics: chars, LastUpdate: s.LastUpdate,
	}
}

func relationshipModels(s *domain.ServiceSpecification) []RelationshipModel {
	out := make([]RelationshipModel, len(s.Relationships))
	for i, r := range s.Relationships {
		out[i] = RelationshipModel{SourceID: s.ID, Position: i, TargetID: r.ID, Name: r.Name,
			RelationshipType: r.RelationshipType, Role: r.Role}
	}
	return out
}

func (m SpecificationModel) toDomain(rels []RelationshipModel, offerings []OfferingModel) *domain.ServiceSpecification {
	chars := make([]domain.Characteristic, len(m.Characteristics))
	for i, c := range m.Characteristics {
		chars[i] = domain.Characteristic(c)
	}
	relationships := make([]domain.Relationship, len(rels))
	for i, r := range rels {
		relationships[i] = domain.Relationship{ID: r.TargetID, Name: r.Name, RelationshipType: r.RelationshipType, Role: r.Role}
	}
	productOfferings := make([]string, len(offerings))
	for i, o := range offerings {
		productOfferings[i] = o.OfferingID
	}
	return &domain.ServiceSpecification{
		ProductOfferings: productOfferings,
		ID:               m.ID, Name: m.Name, Description: m.Description, Version: m.Version, Type: m.SpecType,
		LifecycleStatus: m.LifecycleStatus, IsBundle: m.IsBundle,
		ValidFor:   domain.TimePeriod{StartDateTime: utc(m.ValidForStart), EndDateTime: utc(m.ValidForEnd)},
		LastUpdate: m.LastUpdate.UTC(), Characteristics: chars, Relationships: relationships,
	}
}

// utc returns t in UTC (the driver hands times back in the session's zone); nil stays nil.
func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
