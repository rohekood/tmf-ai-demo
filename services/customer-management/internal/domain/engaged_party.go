package domain

import "encoding/json"

// The two party types a customer can be engaged with (TMF632 Individual and Organization). They are
// separate Party Management resources with separate ids, so a party id never changes type.
const (
	PartyTypeIndividual   = "Individual"
	PartyTypeOrganization = "Organization"
)

// ValidPartyType reports whether t is Individual or Organization.
func ValidPartyType(t string) bool {
	return t == PartyTypeIndividual || t == PartyTypeOrganization
}

// EngagedParty is the TMF629 engagedParty reference of a customer: the party's id and its
// @referredType. It is derived from the stored party id and type (Customer.PartyID, PartyType),
// never a second copy.
type EngagedParty struct {
	ID           string `json:"id"`
	ReferredType string `json:"@referredType,omitempty"`
}

// EngagedParty returns the customer's TMF629 engagedParty reference, nil when it has no party.
func (c Customer) EngagedParty() *EngagedParty {
	if c.PartyID == "" {
		return nil
	}
	return &EngagedParty{ID: c.PartyID, ReferredType: c.PartyType}
}

// MarshalJSON adds the TMF629 engagedParty to the customer's JSON, next to the flat partyId and
// partyType fields that existing consumers (events, query.customer.get readers, the BFF) read.
func (c Customer) MarshalJSON() ([]byte, error) {
	type plain Customer // no methods: avoids recursing into MarshalJSON
	return json.Marshal(struct {
		plain
		EngagedParty *EngagedParty `json:"engagedParty,omitempty"`
	}{plain: plain(c), EngagedParty: c.EngagedParty()})
}
