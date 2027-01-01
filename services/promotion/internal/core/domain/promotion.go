// Package domain holds the TMF671 Promotion model of the promotion service, restricted to the
// subset the owner agreed (docs/design/05_promotion_campaign_flow.md section 4): one unconditional
// percentage action per offering, validFor start inclusive and end exclusive, no coupons, fixed
// amounts or targeting. It has no dependency on storage or transport.
package domain

import (
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

// TMF671 lifecycleStatus values. Only StatusRelease is live for Pricing; every other status means
// Pricing has no campaign. StatusRetirement is terminal.
const (
	StatusDraft           = "draft"
	StatusTest            = "test"
	StatusWaitForApproval = "waitForApproval"
	StatusRelease         = "release"
	StatusSuspend         = "suspend"
	StatusRetirement      = "retirement"
)

const (
	// TypeDiscount is the only promotionType supported (Award and Reduction are rejected).
	TypeDiscount = "Discount"
	// ActionPercentage is the only actionType supported: a TMF extension of TMF671's open string.
	ActionPercentage = "percentage"
	// ReferredTypeOffering is the @referredType of an action's actionEntityRef.
	ReferredTypeOffering = "ProductOffering"

	maxNameLength = 200
)

var statuses = []string{StatusDraft, StatusTest, StatusWaitForApproval, StatusRelease, StatusSuspend, StatusRetirement}

// Errors the repository and use case report; the HTTP adapter maps each to a status.
var ErrNotFound = errors.New("promotion not found")

// ValidationError reports input that breaks a rule of the supported subset; Message names the
// field as the TMF payload spells it.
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

// TimePeriod is a TMF validFor: the start is inclusive, the end exclusive, either may be open (nil).
type TimePeriod struct {
	StartDateTime *time.Time
	EndDateTime   *time.Time
}

// Action is a PromotionAction: a percentage off, of one offering or of every offering.
type Action struct {
	Type string
	// Value is the decimal string of the percentage, in (0, 100].
	Value string
	// OfferingID is the actionEntityRef id (a product offering uuid); empty: every offering.
	OfferingID string
}

// Pattern is a PromotionPattern. The supported subset is unconditional and has no validity of its
// own, so the two fields that carry what is rejected are kept only to be rejected.
type Pattern struct {
	Name        string
	Description string
	// Priority is accepted and ignored: campaigns add up, there is no precedence.
	Priority *int
	// Criteria counts the PromotionCriteria of the request's criteriaGroup (always 0 when valid).
	Criteria int
	// HasValidFor is true when the request gave the pattern a validFor (rejected).
	HasValidFor bool
	Actions     []Action
}

// Promotion is a TMF671 Promotion.
type Promotion struct {
	ID              string
	Name            string
	Description     string
	PromotionType   string
	LifecycleStatus string
	ValidFor        TimePeriod
	LastUpdate      time.Time
	Patterns        []Pattern
}

// ApplyDefaults fills what a create request may leave out: promotionType Discount and
// lifecycleStatus draft.
func (p *Promotion) ApplyDefaults() {
	if p.PromotionType == "" {
		p.PromotionType = TypeDiscount
	}
	if p.LifecycleStatus == "" {
		p.LifecycleStatus = StatusDraft
	}
}

var decimalRE = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

// Validate checks the rules of the supported subset (design section 4).
func (p *Promotion) Validate() error {
	name := strings.TrimSpace(p.Name)
	switch {
	case name == "":
		return invalid("name is required")
	case len([]rune(name)) > maxNameLength:
		return invalid("name must be at most %d characters", maxNameLength)
	case p.PromotionType != TypeDiscount:
		return invalid("promotionType must be %s: Award and Reduction are not supported", TypeDiscount)
	case !contains(statuses, p.LifecycleStatus):
		return invalid("lifecycleStatus must be one of %s", StatusList())
	}
	if v := p.ValidFor; v.StartDateTime != nil && v.EndDateTime != nil && !v.EndDateTime.After(*v.StartDateTime) {
		return invalid("validFor.endDateTime must be after validFor.startDateTime")
	}
	if len(p.Patterns) != 1 {
		return invalid("pattern must hold exactly one PromotionPattern")
	}
	return p.Patterns[0].validate()
}

func (pt Pattern) validate() error {
	switch {
	case pt.Criteria > 0:
		return invalid("pattern[0].criteriaGroup must be empty: criteria and targeting are not supported")
	case pt.HasValidFor:
		return invalid("pattern[0].validFor is not supported: the promotion's validFor is the only validity")
	case len(pt.Actions) == 0:
		return invalid("pattern[0].action must hold at least one action")
	}
	var percent *big.Rat
	scoped := 0
	seen := map[string]bool{}
	for i, a := range pt.Actions {
		if a.Type != ActionPercentage {
			return invalid("pattern[0].action[%d].actionType must be %q: coupons, fixed amounts and other action types are not supported", i, ActionPercentage)
		}
		value, ok := parsePercent(a.Value)
		if !ok {
			return invalid("pattern[0].action[%d].actionValue must be a decimal greater than 0 and at most 100", i)
		}
		if percent == nil {
			percent = value
		} else if percent.Cmp(value) != 0 {
			return invalid("pattern[0].action[%d].actionValue differs from the other actions: one percentage per promotion", i)
		}
		if a.OfferingID == "" {
			continue
		}
		if _, err := uuid.Parse(a.OfferingID); err != nil {
			return invalid("pattern[0].action[%d].actionEntityRef.id must be a product offering uuid", i)
		}
		if seen[a.OfferingID] {
			return invalid("pattern[0].action[%d].actionEntityRef.id %q is named by another action", i, a.OfferingID)
		}
		seen[a.OfferingID] = true
		scoped++
	}
	if scoped != 0 && scoped != len(pt.Actions) {
		return invalid("pattern[0].action mixes actions for an offering with an action for every offering")
	}
	return nil
}

// parsePercent reads a decimal string in (0, 100].
func parsePercent(s string) (*big.Rat, bool) {
	if !decimalRE.MatchString(s) {
		return nil, false
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() <= 0 || r.Cmp(big.NewRat(100, 1)) > 0 {
		return nil, false
	}
	return r, true
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// Patch is a merge patch (Promotion_Update): a nil field is left alone. ValidFor replaces the whole
// period (the zero TimePeriod opens both ends); Patterns replaces the whole pattern list, as a
// JSON merge patch replaces an array.
type Patch struct {
	Name            *string
	Description     *string
	PromotionType   *string
	LifecycleStatus *string
	ValidFor        *TimePeriod
	Patterns        *[]Pattern
}

// Apply returns p with the patch applied; the result still has to pass Validate. A retired
// promotion keeps its status: retirement is terminal.
func (p Promotion) Apply(patch Patch) (Promotion, error) {
	if patch.LifecycleStatus != nil && p.LifecycleStatus == StatusRetirement && *patch.LifecycleStatus != StatusRetirement {
		return Promotion{}, invalid("lifecycleStatus cannot change: %s is terminal", StatusRetirement)
	}
	if patch.Name != nil {
		p.Name = *patch.Name
	}
	if patch.Description != nil {
		p.Description = *patch.Description
	}
	if patch.PromotionType != nil {
		p.PromotionType = *patch.PromotionType
	}
	if patch.LifecycleStatus != nil {
		p.LifecycleStatus = *patch.LifecycleStatus
	}
	if patch.ValidFor != nil {
		p.ValidFor = *patch.ValidFor
	}
	if patch.Patterns != nil {
		p.Patterns = *patch.Patterns
	}
	return p, nil
}

// ValidStatus reports whether s is a TMF671 lifecycleStatus this service accepts.
func ValidStatus(s string) bool { return contains(statuses, s) }

// StatusList is the accepted lifecycleStatus values, comma separated, for error messages.
func StatusList() string { return strings.Join(statuses, ", ") }
