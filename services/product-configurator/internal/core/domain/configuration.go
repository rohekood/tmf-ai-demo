package domain

import (
	"fmt"
	"slices"
	"strings"
)

// Violation codes: stable values a client can switch on.
const (
	CodeOfferingUnknown      = "OFFERING_UNKNOWN"
	CodeOfferingUnavailable  = "OFFERING_UNAVAILABLE"
	CodeDependencyMissing    = "DEPENDENCY_MISSING"
	CodeIncompatible         = "INCOMPATIBLE_OFFERINGS"
	CodeQuantityLimitExceeds = "QUANTITY_LIMIT_EXCEEDED"
)

// Offering is a catalog product offering reduced to what the rules read.
type Offering struct {
	ID         string
	Name       string
	Categories []string // category names
	// Available: Active, sellable and inside its validity period now.
	Available bool
}

// InCategory reports whether the offering is in the named category (case-insensitive).
func (o Offering) InCategory(name string) bool {
	return slices.ContainsFunc(o.Categories, func(c string) bool { return strings.EqualFold(c, name) })
}

// Item is one line of a configuration: an offering and how many of it.
type Item struct {
	OfferingID string
	Quantity   int
}

// Violation is one reason a configuration is refused. PolicyID is empty for a catalog reason
// (unknown or unavailable offering); Offerings are the ids involved, sorted.
type Violation struct {
	Code      string
	PolicyID  string
	RuleIndex int
	Message   string
	Offerings []string
}

// Check evaluates a configuration against the catalog and the policies and returns every
// violation (none means the configuration is valid). Only Active policies are evaluated;
// the caller passes them in a stable order, which is the order of the violations.
//
// Items naming the same offering are merged (quantities add up). An offering the catalog does not
// know is OFFERING_UNKNOWN and takes no part in the rules (it has no categories to match); one
// that is not available is OFFERING_UNAVAILABLE and does take part, so a configuration is not
// told twice about the same problem.
func Check(items []Item, catalog []Offering, policies []Policy) []Violation {
	byID := make(map[string]Offering, len(catalog))
	for _, o := range catalog {
		byID[o.ID] = o
	}
	var out []Violation
	var lines []line // known offerings with their merged quantity, in first-mention order
	seen := map[string]int{}
	for _, it := range items {
		if i, ok := seen[it.OfferingID]; ok {
			if i >= 0 { // -1 marks an unknown id, already reported
				lines[i].qty += it.Quantity
			}
			continue
		}
		o, ok := byID[it.OfferingID]
		if !ok {
			seen[it.OfferingID] = -1
			out = append(out, Violation{Code: CodeOfferingUnknown, Message: fmt.Sprintf("offering %q is not in the catalog", it.OfferingID), Offerings: []string{it.OfferingID}})
			continue
		}
		seen[it.OfferingID] = len(lines)
		lines = append(lines, line{o, it.Quantity})
		if !o.Available {
			out = append(out, Violation{Code: CodeOfferingUnavailable, Message: fmt.Sprintf("offering %q is not available (not Active, not sellable or outside its validity period)", o.Name), Offerings: []string{o.ID}})
		}
	}
	for _, p := range policies {
		if p.Status != StatusActive {
			continue
		}
		for i, r := range p.Rules {
			if v, bad := evaluate(r, lines); bad {
				v.PolicyID, v.RuleIndex = p.ID, i
				if r.Message != "" {
					v.Message = r.Message
				}
				out = append(out, v)
			}
		}
	}
	return out
}

type line struct {
	o   Offering
	qty int
}

func matching(sel Selector, lines []line) []line {
	var out []line
	for _, l := range lines {
		if sel.Matches(l.o) {
			out = append(out, l)
		}
	}
	return out
}

func ids(lines ...[]line) []string {
	var out []string
	for _, ls := range lines {
		for _, l := range ls {
			out = append(out, l.o.ID)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func names(ls []line) string {
	n := make([]string, len(ls))
	for i, l := range ls {
		n[i] = fmt.Sprintf("%q", l.o.Name)
	}
	slices.Sort(n)
	return strings.Join(n, ", ")
}

// evaluate applies one rule; the bool is true when the rule is violated.
func evaluate(r Rule, lines []line) (Violation, bool) {
	subjects := matching(r.Subject, lines)
	switch r.Type {
	case RuleRequires:
		// The dependency must be another line: an offering never satisfies its own requirement.
		missing := slices.DeleteFunc(slices.Clone(subjects), func(s line) bool {
			return slices.ContainsFunc(matching(r.Target, lines), func(t line) bool { return t.o.ID != s.o.ID })
		})
		if len(missing) == 0 {
			return Violation{}, false
		}
		return Violation{Code: CodeDependencyMissing, Offerings: ids(missing),
			Message: fmt.Sprintf("%s requires an offering of %s in the configuration", names(missing), r.Target)}, true
	case RuleExcludes:
		var clash []line
		targets := matching(r.Target, lines)
		for _, s := range subjects {
			if slices.ContainsFunc(targets, func(t line) bool { return t.o.ID != s.o.ID }) {
				clash = append(clash, s)
			}
		}
		if len(clash) == 0 {
			return Violation{}, false
		}
		var others []line
		for _, t := range targets {
			if slices.ContainsFunc(clash, func(s line) bool { return s.o.ID != t.o.ID }) {
				others = append(others, t)
			}
		}
		return Violation{Code: CodeIncompatible, Offerings: ids(clash, others),
			Message: fmt.Sprintf("%s cannot be combined with %s", names(clash), names(others))}, true
	case RuleMaxQuantity:
		total := 0
		for _, s := range subjects {
			total += s.qty
		}
		if total <= r.Max {
			return Violation{}, false
		}
		return Violation{Code: CodeQuantityLimitExceeds, Offerings: ids(subjects),
			Message: fmt.Sprintf("the configuration holds %d of %s, at most %d allowed", total, r.Subject, r.Max)}, true
	}
	// A type Policy.Validate would have refused cannot be evaluated; it is skipped, not guessed at.
	return Violation{}, false
}
