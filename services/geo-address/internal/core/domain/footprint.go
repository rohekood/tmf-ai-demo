package domain

import "strings"

// Zone and technology every served address gets: the network of the demo is one GPON area. They
// are the values mock-gis answers, so qualification sees the same data from either provider.
const (
	DefaultZone       = "ZONE_A"
	DefaultTechnology = "GPON"
)

// Reasons a feasibility check gives for refusing an address.
const (
	ReasonInvalidAddress = "INVALID_ADDRESS"
	ReasonOutOfFootprint = "OUT_OF_FOOTPRINT"
)

// Footprint is the area the network serves: every city except the unserved ones.
type Footprint struct {
	unserved map[string]bool
}

// NewFootprint returns a footprint that serves every city but the listed ones (compared without
// regard to case or surrounding whitespace; blanks are ignored).
func NewFootprint(unservedCities []string) Footprint {
	m := make(map[string]bool, len(unservedCities))
	for _, c := range unservedCities {
		if c = strings.ToLower(strings.TrimSpace(c)); c != "" {
			m[c] = true
		}
	}
	return Footprint{unserved: m}
}

// Feasibility is the technical feasibility of a service at an address.
type Feasibility struct {
	Feasible   bool
	Reason     string // empty when feasible
	Failures   []Failure
	Zone       string
	Technology string
}

// Serves reports whether the footprint covers the city of a normalized address.
func (f Footprint) Serves(a Address) bool { return !f.unserved[strings.ToLower(a.City)] }

// Assess decides the feasibility of a normalized address: an invalid address is never feasible,
// a valid one is feasible unless its city is outside the footprint.
func (f Footprint) Assess(a Address) Feasibility {
	if failures := Validate(a); len(failures) > 0 {
		return Feasibility{Reason: ReasonInvalidAddress, Failures: failures}
	}
	if !f.Serves(a) {
		return Feasibility{Reason: ReasonOutOfFootprint}
	}
	return Feasibility{Feasible: true, Zone: DefaultZone, Technology: DefaultTechnology}
}
