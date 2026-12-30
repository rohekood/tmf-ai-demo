// Package domain holds the rules of the Product Configurator (TMF C027) and the policy it reads
// them from (a TMF644-style Policy Management subset). It is pure: no I/O, no clock.
package domain

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Policy lifecycle statuses. Only an Active policy is evaluated by the configurator.
const (
	StatusActive   = "Active"
	StatusInactive = "Inactive"
)

// Rule types a policy can carry.
const (
	// RuleRequires: when a configuration holds an offering matching Subject it must also hold
	// another offering matching Target (a dependency).
	RuleRequires = "requires"
	// RuleExcludes: a configuration must not hold an offering matching Subject together with
	// another one matching Target (a compatibility rule).
	RuleExcludes = "excludes"
	// RuleMaxQuantity: the offerings matching Subject may add up to at most Max in quantity.
	RuleMaxQuantity = "maxQuantity"
)

// Limits of a stored policy.
const (
	MaxNameLen    = 255
	MaxRules      = 20
	MaxMessageLen = 500
	MaxQuantity   = 1_000_000
)

var (
	// ErrNotFound: no policy has the id.
	ErrNotFound = errors.New("policy not found")
	// ErrInvalid wraps every reason a policy or a configuration request is refused for.
	ErrInvalid = errors.New("invalid request")
	// ErrDependency: the catalog did not answer (or answered something unusable). Callers must not
	// read it as "the configuration is fine".
	ErrDependency = errors.New("dependency unavailable")
)

// idPattern is what a policy id may look like: plain identifier characters, 1 to 64 of them.
var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}$`)

// ValidID reports whether s can be a policy id.
func ValidID(s string) bool { return idPattern.MatchString(s) }

// Selector picks offerings: by id or name (Offering) or by category name (Category). Exactly one
// is set. Names are compared case-insensitively; the demo catalog generates its offering ids, so
// the seeded policies name the offerings.
type Selector struct {
	Offering string
	Category string
}

// Matches reports whether the offering is picked.
func (s Selector) Matches(o Offering) bool {
	if s.Offering != "" {
		return o.ID == s.Offering || strings.EqualFold(o.Name, s.Offering)
	}
	return o.InCategory(s.Category)
}

// String is the selector in a message.
func (s Selector) String() string {
	if s.Offering != "" {
		return fmt.Sprintf("offering %q", s.Offering)
	}
	return fmt.Sprintf("category %q", s.Category)
}

func (s Selector) validate(field string) error {
	switch {
	case s.Offering != "" && s.Category != "":
		return fmt.Errorf("%w: %s must name an offering or a category, not both", ErrInvalid, field)
	case strings.TrimSpace(s.Offering) == "" && strings.TrimSpace(s.Category) == "":
		return fmt.Errorf("%w: %s must name an offering or a category", ErrInvalid, field)
	case len(s.Offering) > MaxNameLen || len(s.Category) > MaxNameLen:
		return fmt.Errorf("%w: %s is longer than %d characters", ErrInvalid, field, MaxNameLen)
	}
	return nil
}

// Rule is one rule of a policy. Target is used by requires and excludes, Max by maxQuantity.
type Rule struct {
	Type    string
	Subject Selector
	Target  Selector
	Max     int
	// Message replaces the generated violation message when set.
	Message string
}

func (r Rule) validate(i int) error {
	field := func(f string) string { return fmt.Sprintf("policyRule[%d].%s", i, f) }
	if err := r.Subject.validate(field("subject")); err != nil {
		return err
	}
	switch r.Type {
	case RuleRequires, RuleExcludes:
		if err := r.Target.validate(field("target")); err != nil {
			return err
		}
		if r.Subject.Offering != "" && strings.EqualFold(r.Subject.Offering, r.Target.Offering) {
			// A line is never compared with itself: excludes could never fire and requires would
			// always fire. Two category selectors may be equal (two offerings of one category).
			return fmt.Errorf("%w: %s must differ from %s: a %s rule cannot relate offering %q to itself",
				ErrInvalid, field("target"), field("subject"), r.Type, r.Subject.Offering)
		}
		if r.Max != 0 {
			return fmt.Errorf("%w: %s applies to maxQuantity rules only", ErrInvalid, field("max"))
		}
	case RuleMaxQuantity:
		if r.Target != (Selector{}) {
			return fmt.Errorf("%w: %s does not apply to a maxQuantity rule", ErrInvalid, field("target"))
		}
		if r.Max < 1 || r.Max > MaxQuantity {
			return fmt.Errorf("%w: %s must be between 1 and %d", ErrInvalid, field("max"), MaxQuantity)
		}
	default:
		return fmt.Errorf("%w: %s must be %s, %s or %s", ErrInvalid, field("ruleType"), RuleRequires, RuleExcludes, RuleMaxQuantity)
	}
	if len(r.Message) > MaxMessageLen {
		return fmt.Errorf("%w: %s is longer than %d characters", ErrInvalid, field("message"), MaxMessageLen)
	}
	return nil
}

// Policy is a stored policy (TMF644 Policy, reduced to a name, a status and its rules).
type Policy struct {
	ID          string
	Name        string
	Description string
	Status      string
	Version     int
	Rules       []Rule
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// Validate refuses a policy that cannot be stored or evaluated.
func (p Policy) Validate() error {
	switch {
	case strings.TrimSpace(p.Name) == "":
		return fmt.Errorf("%w: name is required", ErrInvalid)
	case len(p.Name) > MaxNameLen:
		return fmt.Errorf("%w: name is longer than %d characters", ErrInvalid, MaxNameLen)
	case p.Status != StatusActive && p.Status != StatusInactive:
		return fmt.Errorf("%w: lifecycleStatus must be %s or %s", ErrInvalid, StatusActive, StatusInactive)
	case len(p.Rules) == 0 || len(p.Rules) > MaxRules:
		return fmt.Errorf("%w: policyRule must hold 1 to %d rules", ErrInvalid, MaxRules)
	}
	for i, r := range p.Rules {
		if err := r.validate(i); err != nil {
			return err
		}
	}
	return nil
}

// UnknownReferences lists, as warnings, every offering or category the rules name that the catalog
// does not have: an offering is known by id or name, a category by name (case-insensitive). A
// reference that matches nothing makes a requires rule fire for ever and the other rules never
// fire. It is pure: the catalog is read by the caller.
func UnknownReferences(rules []Rule, offerings []Offering) []string {
	var out []string
	check := func(i int, field string, s Selector) {
		if s == (Selector{}) {
			return
		}
		if !slices.ContainsFunc(offerings, s.Matches) {
			out = append(out, fmt.Sprintf("policyRule[%d].%s: the catalog has no %s", i, field, s))
		}
	}
	for i, r := range rules {
		check(i, "subject", r.Subject)
		check(i, "target", r.Target)
	}
	return out
}
