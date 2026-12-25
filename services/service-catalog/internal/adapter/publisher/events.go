package publisher

import (
	"time"

	"tmf/services/service-catalog/internal/core/domain"
)

// The event bodies. A created or updated event carries the whole ServiceSpecification in its TMF633
// representation (the REST API's JSON, without the relative hrefs: the publisher does not know the
// host a consumer reaches the service under), so a consumer that caches the catalog needs no call
// back. A deleted event carries the id and the service's own time of the delete.

type specificationEvent struct {
	Specification specPayload `json:"serviceSpecification"`
}

type deletedEvent struct {
	ID        string    `json:"id"`
	DeletedAt time.Time `json:"deletedAt"`
}

type specPayload struct {
	ID              string                `json:"id"`
	Name            string                `json:"name"`
	Description     string                `json:"description,omitempty"`
	Version         string                `json:"version"`
	Type            string                `json:"@type"`
	LifecycleStatus string                `json:"lifecycleStatus"`
	IsBundle        bool                  `json:"isBundle"`
	LastUpdate      string                `json:"lastUpdate"`
	ValidFor        *periodPayload        `json:"validFor,omitempty"`
	Characteristics []characteristicEvent `json:"serviceSpecCharacteristic"`
	Relationships   []relationshipEvent   `json:"serviceSpecRelationship"`
	// ProductOfferings are the product offerings the specification is the service of (the
	// offering to service link order decomposition replicates).
	ProductOfferings []offeringEvent `json:"productOffering"`
}

type offeringEvent struct {
	ID string `json:"id"`
}

type periodPayload struct {
	StartDateTime *string `json:"startDateTime,omitempty"`
	EndDateTime   *string `json:"endDateTime,omitempty"`
}

type characteristicEvent struct {
	Name         string `json:"name"`
	Description  string `json:"description,omitempty"`
	ValueType    string `json:"valueType,omitempty"`
	Configurable bool   `json:"configurable"`
}

type relationshipEvent struct {
	ID               string `json:"id"`
	Name             string `json:"name,omitempty"`
	RelationshipType string `json:"relationshipType"`
	Role             string `json:"role,omitempty"`
}

func toPayload(s domain.ServiceSpecification) specPayload {
	out := specPayload{
		ID: s.ID, Name: s.Name, Description: s.Description, Version: s.Version, Type: s.Type,
		LifecycleStatus: s.LifecycleStatus, IsBundle: s.IsBundle, LastUpdate: s.LastUpdate.UTC().Format(time.RFC3339),
		Characteristics:  make([]characteristicEvent, len(s.Characteristics)),
		Relationships:    make([]relationshipEvent, len(s.Relationships)),
		ProductOfferings: make([]offeringEvent, len(s.ProductOfferings)),
	}
	for i, id := range s.ProductOfferings {
		out.ProductOfferings[i] = offeringEvent{ID: id}
	}
	if s.ValidFor.StartDateTime != nil || s.ValidFor.EndDateTime != nil {
		out.ValidFor = &periodPayload{StartDateTime: formatTime(s.ValidFor.StartDateTime), EndDateTime: formatTime(s.ValidFor.EndDateTime)}
	}
	for i, c := range s.Characteristics {
		out.Characteristics[i] = characteristicEvent(c)
	}
	for i, r := range s.Relationships {
		out.Relationships[i] = relationshipEvent(r)
	}
	return out
}

func formatTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}
