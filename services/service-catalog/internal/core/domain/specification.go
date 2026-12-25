// Package domain holds the TMF633 ServiceSpecification model of the service catalog: customer
// facing (CFS) and resource facing (RFS) specifications and the relationships between them.
// It has no dependency on storage or transport.
package domain

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Specification types (the TMF633 @type of a ServiceSpecification subclass).
const (
	// TypeCFS is a Customer Facing Service specification: what the customer buys and sees.
	TypeCFS = "CustomerFacingServiceSpecification"
	// TypeRFS is a Resource Facing Service specification: the network-side service a CFS is
	// realised by.
	TypeRFS = "ResourceFacingServiceSpecification"
)

// Lifecycle statuses (the TMF633 lifecycleStatus values).
const (
	StatusInStudy  = "In study"
	StatusInDesign = "In design"
	StatusInTest   = "In test"
	StatusActive   = "Active"
	StatusRejected = "Rejected"
	StatusLaunched = "Launched"
	StatusRetired  = "Retired"
	StatusObsolete = "Obsolete"
)

// Relationship types between specifications. Only a dependency must be acyclic: exclusivity is
// symmetric by nature.
const (
	RelDependency   = "dependency"
	RelExclusivity  = "exclusivity"
	RelMigration    = "migration"
	RelSubstitution = "substitution"
)

const (
	defaultVersion   = "1.0"
	defaultValueType = "string"
	maxNameLength    = 255
)

var (
	statuses  = []string{StatusInStudy, StatusInDesign, StatusInTest, StatusActive, StatusRejected, StatusLaunched, StatusRetired, StatusObsolete}
	relTypes  = []string{RelDependency, RelExclusivity, RelMigration, RelSubstitution}
	specTypes = []string{TypeCFS, TypeRFS}
)

// Errors the repository and use case report; the HTTP adapter maps each to a status.
var (
	ErrNotFound      = errors.New("service specification not found")
	ErrAlreadyExists = errors.New("a service specification with this name and version already exists")
	ErrInUse         = errors.New("service specification is still referenced by other specifications")
	// ErrOfferingLinked is returned (wrapped with the offering id) when a product offering is
	// already linked to another specification: an offering decomposes through exactly one.
	ErrOfferingLinked = errors.New("a product offering is already linked to another service specification")
)

// ValidationError reports input that breaks a rule of the model; Message names the field.
type ValidationError struct{ Message string }

func (e *ValidationError) Error() string { return e.Message }

// IsValidation reports whether err is (or wraps) a ValidationError.
func IsValidation(err error) bool {
	var v *ValidationError
	return errors.As(err, &v)
}

func invalid(format string, args ...any) error {
	return &ValidationError{Message: fmt.Sprintf(format, args...)}
}

// TimePeriod is a TMF validFor: either end may be open.
type TimePeriod struct {
	StartDateTime *time.Time
	EndDateTime   *time.Time
}

// Characteristic is a TMF serviceSpecCharacteristic: a parameter a service of this
// specification carries (for CFS_HSI the VlanID, for RFS_GPON the OltID).
type Characteristic struct {
	Name         string
	Description  string
	ValueType    string
	Configurable bool
}

// Relationship is a TMF serviceSpecRelationship from the owning specification to the one named
// by ID. A CFS depends on the RFSs that realise it.
type Relationship struct {
	ID               string
	Name             string
	RelationshipType string
	Role             string
}

// ServiceSpecification is the model of one service: its type (CFS or RFS), version, lifecycle,
// the characteristics a service instance carries and its relationships to other specifications.
type ServiceSpecification struct {
	ID              string
	Name            string
	Description     string
	Version         string
	Type            string
	LifecycleStatus string
	IsBundle        bool
	ValidFor        TimePeriod
	LastUpdate      time.Time
	Characteristics []Characteristic
	Relationships   []Relationship
	// ProductOfferings are the ids of the TMF620 product offerings this specification is the
	// service of: an order for one of them is decomposed into a service of this specification
	// and, for a CFS, the RFSs it depends on. An offering is linked to at most one specification
	// (the repository enforces it across the catalog).
	ProductOfferings []string
}

// ApplyDefaults fills what a create request may leave out: version 1.0, lifecycle "In design"
// and the characteristic value type "string".
func (s *ServiceSpecification) ApplyDefaults() {
	if s.Version == "" {
		s.Version = defaultVersion
	}
	if s.LifecycleStatus == "" {
		s.LifecycleStatus = StatusInDesign
	}
	s.Characteristics = withValueTypes(s.Characteristics)
}

func withValueTypes(in []Characteristic) []Characteristic {
	out := make([]Characteristic, len(in))
	for i, c := range in {
		if c.ValueType == "" {
			c.ValueType = defaultValueType
		}
		out[i] = c
	}
	return out
}

// Validate checks the rules that need no other specification. The messages name the offending
// field as the TMF payload spells it.
func (s *ServiceSpecification) Validate() error {
	name := strings.TrimSpace(s.Name)
	switch {
	case name == "":
		return invalid("name is required")
	case len(name) > maxNameLength:
		return invalid("name must be at most %d characters", maxNameLength)
	case !contains(specTypes, s.Type):
		return invalid("@type must be %s or %s", TypeCFS, TypeRFS)
	case !contains(statuses, s.LifecycleStatus):
		return invalid("lifecycleStatus must be one of %s", strings.Join(statuses, ", "))
	case strings.TrimSpace(s.Version) == "":
		return invalid("version is required")
	}
	if p := s.ValidFor; p.StartDateTime != nil && p.EndDateTime != nil && p.EndDateTime.Before(*p.StartDateTime) {
		return invalid("validFor.endDateTime must not be before validFor.startDateTime")
	}
	if err := s.validateCharacteristics(); err != nil {
		return err
	}
	if err := s.validateRelationships(); err != nil {
		return err
	}
	return s.validateProductOfferings()
}

func (s *ServiceSpecification) validateProductOfferings() error {
	seen := map[string]bool{}
	for i, id := range s.ProductOfferings {
		switch {
		case strings.TrimSpace(id) == "":
			return invalid("productOffering[%d].id is required", i)
		case seen[id]:
			return invalid("duplicate productOffering %q", id)
		}
		seen[id] = true
	}
	return nil
}

func (s *ServiceSpecification) validateCharacteristics() error {
	seen := map[string]bool{}
	for i, c := range s.Characteristics {
		switch {
		case strings.TrimSpace(c.Name) == "":
			return invalid("serviceSpecCharacteristic[%d].name is required", i)
		case seen[c.Name]:
			return invalid("duplicate serviceSpecCharacteristic name %q", c.Name)
		}
		seen[c.Name] = true
	}
	return nil
}

func (s *ServiceSpecification) validateRelationships() error {
	type key struct{ id, kind string }
	seen := map[key]bool{}
	for i, r := range s.Relationships {
		switch {
		case strings.TrimSpace(r.ID) == "":
			return invalid("serviceSpecRelationship[%d].id is required", i)
		case !contains(relTypes, r.RelationshipType):
			return invalid("serviceSpecRelationship[%d].relationshipType must be one of %s", i, strings.Join(relTypes, ", "))
		case r.ID == s.ID:
			return invalid("serviceSpecRelationship[%d]: a specification cannot relate to itself", i)
		case seen[key{r.ID, r.RelationshipType}]:
			return invalid("duplicate serviceSpecRelationship %q (%s)", r.ID, r.RelationshipType)
		}
		seen[key{r.ID, r.RelationshipType}] = true
	}
	return nil
}

// CheckRelationshipTarget applies the rule that needs the other specification: a resource
// facing specification cannot relate to a customer facing one (the decomposition runs from the
// customer-facing service down to the resources, never back up).
func (s *ServiceSpecification) CheckRelationshipTarget(target ServiceSpecification) error {
	if s.Type == TypeRFS && target.Type == TypeCFS {
		return invalid("a resource facing specification cannot relate to the customer facing specification %q", target.ID)
	}
	return nil
}

// SpecificationPatch is a TMF merge patch: a nil field is left as it is, a set one replaces the
// value (a list replaces the whole list). Type is only carried so the use case can refuse a
// change: the type of a specification is fixed.
type SpecificationPatch struct {
	Name            *string
	Description     *string
	Version         *string
	LifecycleStatus *string
	Type            *string
	IsBundle        *bool
	ValidFor        *TimePeriod
	Characteristics *[]Characteristic
	Relationships   *[]Relationship
	// ProductOfferings replaces the whole list of linked product offering ids.
	ProductOfferings *[]string
}

// Apply returns s with the patch's fields replaced; s itself is not modified.
func (p SpecificationPatch) Apply(s ServiceSpecification) ServiceSpecification {
	if p.Name != nil {
		s.Name = *p.Name
	}
	if p.Description != nil {
		s.Description = *p.Description
	}
	if p.Version != nil {
		s.Version = *p.Version
	}
	if p.LifecycleStatus != nil {
		s.LifecycleStatus = *p.LifecycleStatus
	}
	if p.IsBundle != nil {
		s.IsBundle = *p.IsBundle
	}
	if p.ValidFor != nil {
		s.ValidFor = *p.ValidFor
	}
	if p.Characteristics != nil {
		s.Characteristics = withValueTypes(*p.Characteristics)
	}
	if p.Relationships != nil {
		s.Relationships = append([]Relationship(nil), *p.Relationships...)
	}
	if p.ProductOfferings != nil {
		s.ProductOfferings = append([]string(nil), *p.ProductOfferings...)
	}
	return s
}

func contains(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}
