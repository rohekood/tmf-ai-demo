package domain

import (
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ErrUnknownResource is returned when an id names no stored check or validation (also for
// anything that is not an id the service can have issued).
var ErrUnknownResource = errors.New("unknown resource")

// ReasonTechnologyUnavailable refuses a service specification the technology offered at the
// address cannot carry.
const ReasonTechnologyUnavailable = "TECHNOLOGY_UNAVAILABLE"

// Resource states and results of the stored resources.
const (
	StateDone         = "done"
	ResultQualified   = "qualified"
	ResultUnqualified = "unqualified"
	ResultSuccess     = "success"
	ResultFail        = "fail"
	ResultPartial     = "partial"
)

// NewResourceID returns the id of a stored check or validation: a random (version 4) UUID, as
// for addresses, so it reveals nothing and cannot be guessed.
func NewResourceID() string { return uuid.NewString() }

// IsResourceID reports whether s has the form of an id NewResourceID can have returned.
func IsResourceID(s string) bool { return IsAddressID(s) }

// CheckItem is one place of a stored CheckServiceQualification. It holds the address as
// normalized, which is personal data.
type CheckItem struct {
	ID              string
	SpecificationID string // empty when the request named none
	Role            string
	Address         Address
	Feasible        bool
	Zone            string // set when feasible
	Technology      string // set when feasible
	Reason          string // set when not feasible
	Label           string // set when not feasible
}

// Result is the qualificationResult of the item.
func (i CheckItem) Result() string {
	if i.Feasible {
		return ResultQualified
	}
	return ResultUnqualified
}

// Check is a stored CheckServiceQualification. Its Items keep the order of the request.
type Check struct {
	ID    string
	State string
	Date  time.Time
	Items []CheckItem
}

// CheckFilter selects stored checks: those with an item of the specification and/or result (one
// item must match both). Limit and Offset page the list, newest first.
type CheckFilter struct {
	SpecificationID string
	Result          string
	Limit           int
	Offset          int
}

// Validation is a stored GeographicAddressValidation. Submitted is the address as normalized;
// AddressID is its register id when it was valid. A partial validation has no AddressID: Missing
// says what the address lacks and Alternatives (only when the client asked) the candidates, which
// have no id until the client submits the one it picks.
type Validation struct {
	ID           string
	State        string
	Result       string
	Date         time.Time
	Submitted    Address
	Failures     []Failure
	AddressID    string
	Missing      []Failure
	Alternatives []Address
	// ProvideAlternative echoes the request flag (TMF673 carries it on the resource).
	ProvideAlternative bool
}

// SpecTechnologies is the table that maps a service specification to the access technologies
// that can deliver it. A specification not in the table has no technology requirement.
type SpecTechnologies map[string][]string

// ParseSpecTechnologies reads the table from "spec=TECH,TECH;spec=TECH": entries separated by
// semicolons, a specification id, an equals sign and one or more comma-separated technologies.
// Blank is the empty table.
func ParseSpecTechnologies(s string) (SpecTechnologies, error) {
	t := SpecTechnologies{}
	for _, entry := range strings.Split(s, ";") {
		if strings.TrimSpace(entry) == "" {
			continue
		}
		spec, techs, ok := strings.Cut(entry, "=")
		spec = strings.TrimSpace(spec)
		if !ok || spec == "" {
			return nil, errors.New("specification technologies: entries are spec=TECH[,TECH]")
		}
		if _, dup := t[spec]; dup {
			return nil, errors.New("specification technologies: a specification is listed twice")
		}
		for _, tech := range strings.Split(techs, ",") {
			if tech = strings.TrimSpace(tech); tech != "" {
				t[spec] = append(t[spec], tech)
			}
		}
		if len(t[spec]) == 0 {
			return nil, errors.New("specification technologies: an entry needs at least one technology")
		}
	}
	return t, nil
}

// Allows reports whether technology can deliver the specification (case-insensitively); a
// specification the table does not list, or none, allows every technology.
func (t SpecTechnologies) Allows(spec, technology string) bool {
	techs, ok := t[spec]
	if !ok {
		return true
	}
	for _, x := range techs {
		if strings.EqualFold(x, technology) {
			return true
		}
	}
	return false
}
