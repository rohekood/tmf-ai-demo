package handler

import (
	"time"

	"tmf/services/service-catalog/internal/core/domain"
)

// specDTO is the TMF633 ServiceSpecification JSON. Read-only fields (id, href, lastUpdate) are
// ignored on input.
type specDTO struct {
	ID              string           `json:"id,omitempty"`
	Href            string           `json:"href,omitempty"`
	Name            string           `json:"name"`
	Description     string           `json:"description,omitempty"`
	Version         string           `json:"version"`
	Type            string           `json:"@type"`
	LifecycleStatus string           `json:"lifecycleStatus"`
	IsBundle        bool             `json:"isBundle"`
	LastUpdate      *time.Time       `json:"lastUpdate,omitempty"`
	ValidFor        *periodDTO       `json:"validFor,omitempty"`
	Characteristics []characteristic `json:"serviceSpecCharacteristic"`
	Relationships   []relationship   `json:"serviceSpecRelationship"`
	// ProductOfferings is an extension of TMF633 (shaped like TMF620 ProductOfferingRef): the
	// product offerings this specification is the service of.
	ProductOfferings []offeringRef `json:"productOffering"`
}

// offeringRef names a TMF620 product offering.
type offeringRef struct {
	ID string `json:"id"`
}

type periodDTO struct {
	StartDateTime *string `json:"startDateTime,omitempty"`
	EndDateTime   *string `json:"endDateTime,omitempty"`
}

type characteristic struct {
	Name         string `json:"name"`
	Description  string `json:"description,omitempty"`
	ValueType    string `json:"valueType,omitempty"`
	Configurable bool   `json:"configurable"`
}

type relationship struct {
	ID               string `json:"id"`
	Href             string `json:"href,omitempty"`
	Name             string `json:"name,omitempty"`
	RelationshipType string `json:"relationshipType"`
	Role             string `json:"role,omitempty"`
}

// patchDTO is a merge patch: a pointer is nil when the field is absent from the body.
type patchDTO struct {
	Name             *string           `json:"name"`
	Description      *string           `json:"description"`
	Version          *string           `json:"version"`
	Type             *string           `json:"@type"`
	LifecycleStatus  *string           `json:"lifecycleStatus"`
	IsBundle         *bool             `json:"isBundle"`
	ValidFor         *periodDTO        `json:"validFor"`
	Characteristics  *[]characteristic `json:"serviceSpecCharacteristic"`
	Relationships    *[]relationship   `json:"serviceSpecRelationship"`
	ProductOfferings *[]offeringRef    `json:"productOffering"`
}

func href(id string) string { return BasePath + "/" + id }

func fromDomain(s *domain.ServiceSpecification) specDTO {
	out := specDTO{
		ID: s.ID, Href: href(s.ID), Name: s.Name, Description: s.Description, Version: s.Version,
		Type: s.Type, LifecycleStatus: s.LifecycleStatus, IsBundle: s.IsBundle,
		LastUpdate:       &s.LastUpdate,
		Characteristics:  make([]characteristic, len(s.Characteristics)),
		Relationships:    make([]relationship, len(s.Relationships)),
		ProductOfferings: make([]offeringRef, len(s.ProductOfferings)),
	}
	for i, id := range s.ProductOfferings {
		out.ProductOfferings[i] = offeringRef{ID: id}
	}
	if s.ValidFor.StartDateTime != nil || s.ValidFor.EndDateTime != nil {
		out.ValidFor = &periodDTO{StartDateTime: formatTime(s.ValidFor.StartDateTime), EndDateTime: formatTime(s.ValidFor.EndDateTime)}
	}
	for i, c := range s.Characteristics {
		out.Characteristics[i] = characteristic(c)
	}
	for i, r := range s.Relationships {
		out.Relationships[i] = relationship{ID: r.ID, Href: href(r.ID), Name: r.Name, RelationshipType: r.RelationshipType, Role: r.Role}
	}
	return out
}

// toDomain maps a create body; ok is false for a date that is not RFC 3339.
func (d specDTO) toDomain() (domain.ServiceSpecification, bool) {
	validFor, ok := d.ValidFor.toDomain()
	if !ok {
		return domain.ServiceSpecification{}, false
	}
	return domain.ServiceSpecification{
		Name: d.Name, Description: d.Description, Version: d.Version, Type: d.Type,
		LifecycleStatus: d.LifecycleStatus, IsBundle: d.IsBundle, ValidFor: validFor,
		Characteristics:  characteristicsToDomain(d.Characteristics),
		Relationships:    relationshipsToDomain(d.Relationships),
		ProductOfferings: offeringsToDomain(d.ProductOfferings),
	}, true
}

func (d patchDTO) toDomain() (domain.SpecificationPatch, bool) {
	p := domain.SpecificationPatch{
		Name: d.Name, Description: d.Description, Version: d.Version, Type: d.Type,
		LifecycleStatus: d.LifecycleStatus, IsBundle: d.IsBundle,
	}
	if d.ValidFor != nil {
		validFor, ok := d.ValidFor.toDomain()
		if !ok {
			return domain.SpecificationPatch{}, false
		}
		p.ValidFor = &validFor
	}
	if d.Characteristics != nil {
		chars := characteristicsToDomain(*d.Characteristics)
		p.Characteristics = &chars
	}
	if d.Relationships != nil {
		rels := relationshipsToDomain(*d.Relationships)
		p.Relationships = &rels
	}
	if d.ProductOfferings != nil {
		offerings := offeringsToDomain(*d.ProductOfferings)
		p.ProductOfferings = &offerings
	}
	return p, true
}

func (p *periodDTO) toDomain() (domain.TimePeriod, bool) {
	if p == nil {
		return domain.TimePeriod{}, true
	}
	start, ok := parseTime(p.StartDateTime)
	if !ok {
		return domain.TimePeriod{}, false
	}
	end, ok := parseTime(p.EndDateTime)
	if !ok {
		return domain.TimePeriod{}, false
	}
	return domain.TimePeriod{StartDateTime: start, EndDateTime: end}, true
}

func characteristicsToDomain(in []characteristic) []domain.Characteristic {
	out := make([]domain.Characteristic, len(in))
	for i, c := range in {
		out[i] = domain.Characteristic(c)
	}
	return out
}

func relationshipsToDomain(in []relationship) []domain.Relationship {
	out := make([]domain.Relationship, len(in))
	for i, r := range in {
		out[i] = domain.Relationship{ID: r.ID, Name: r.Name, RelationshipType: r.RelationshipType, Role: r.Role}
	}
	return out
}

func offeringsToDomain(in []offeringRef) []string {
	out := make([]string, len(in))
	for i, o := range in {
		out[i] = o.ID
	}
	return out
}

func parseTime(raw *string) (*time.Time, bool) {
	if raw == nil {
		return nil, true
	}
	t, err := time.Parse(time.RFC3339, *raw)
	if err != nil {
		return nil, false
	}
	return &t, true
}

func formatTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}
