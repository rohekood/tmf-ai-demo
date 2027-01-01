package handler

import (
	"encoding/json"
	"fmt"
	"time"

	"tmf/services/promotion/internal/core/domain"
)

// promotionDTO is the TMF671 Promotion (and Promotion_Create) as this service reads and writes it.
// Unknown fields are ignored, as TMF clients send read-only and extension fields.
type promotionDTO struct {
	ID              string       `json:"id,omitempty"`
	Href            string       `json:"href,omitempty"`
	Name            string       `json:"name"`
	Description     string       `json:"description,omitempty"`
	PromotionType   string       `json:"promotionType,omitempty"`
	LifecycleStatus string       `json:"lifecycleStatus,omitempty"`
	ValidFor        *periodDTO   `json:"validFor,omitempty"`
	LastUpdate      *time.Time   `json:"lastUpdate,omitempty"`
	Pattern         []patternDTO `json:"pattern"`
	Type            string       `json:"@type,omitempty"`
}

type periodDTO struct {
	StartDateTime *time.Time `json:"startDateTime,omitempty"`
	EndDateTime   *time.Time `json:"endDateTime,omitempty"`
}

// patternDTO is a PromotionPattern. criteriaGroup is read only to count the criteria (any is
// refused) and always written empty; a pattern-level validFor is read only to be refused.
type patternDTO struct {
	Name          string      `json:"name,omitempty"`
	Description   string      `json:"description,omitempty"`
	Priority      *int        `json:"priority,omitempty"`
	CriteriaGroup []groupDTO  `json:"criteriaGroup"`
	ValidFor      *periodDTO  `json:"validFor,omitempty"`
	Action        []actionDTO `json:"action"`
}

// groupDTO is a PromotionCriteriaGroup: a list of PromotionCriteria, never stored.
type groupDTO struct {
	Criteria []json.RawMessage `json:"criteria,omitempty"`
}

type actionDTO struct {
	ActionType      string     `json:"actionType"`
	ActionValue     string     `json:"actionValue"`
	ActionEntityRef *entityRef `json:"actionEntityRef,omitempty"`
}

type entityRef struct {
	ID           string `json:"id"`
	ReferredType string `json:"@referredType,omitempty"`
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func (p *periodDTO) toDomain() domain.TimePeriod {
	if p == nil {
		return domain.TimePeriod{}
	}
	return domain.TimePeriod{StartDateTime: utc(p.StartDateTime), EndDateTime: utc(p.EndDateTime)}
}

func (a actionDTO) toDomain() (domain.Action, error) {
	out := domain.Action{Type: a.ActionType, Value: a.ActionValue}
	if a.ActionEntityRef != nil {
		ref := a.ActionEntityRef
		if ref.ID == "" {
			return out, &domain.ValidationError{Message: "actionEntityRef.id is required"}
		}
		if ref.ReferredType != "" && ref.ReferredType != domain.ReferredTypeOffering {
			return out, &domain.ValidationError{Message: fmt.Sprintf("actionEntityRef.@referredType must be %s", domain.ReferredTypeOffering)}
		}
		out.OfferingID = ref.ID
	}
	return out, nil
}

func (p patternDTO) toDomain(n int) (domain.Pattern, error) {
	out := domain.Pattern{Name: p.Name, Description: p.Description, Priority: p.Priority, HasValidFor: p.ValidFor != nil}
	for _, g := range p.CriteriaGroup {
		out.Criteria += len(g.Criteria)
	}
	for i, a := range p.Action {
		action, err := a.toDomain()
		if err != nil {
			return out, fmt.Errorf("pattern[%d].action[%d].%w", n, i, err)
		}
		out.Actions = append(out.Actions, action)
	}
	return out, nil
}

func patternsToDomain(in []patternDTO) ([]domain.Pattern, error) {
	var out []domain.Pattern
	for n, p := range in {
		pt, err := p.toDomain(n)
		if err != nil {
			return nil, err
		}
		out = append(out, pt)
	}
	return out, nil
}

func (p promotionDTO) toDomain() (domain.Promotion, error) {
	patterns, err := patternsToDomain(p.Pattern)
	if err != nil {
		return domain.Promotion{}, err
	}
	return domain.Promotion{
		Name: p.Name, Description: p.Description, PromotionType: p.PromotionType,
		LifecycleStatus: p.LifecycleStatus, ValidFor: p.ValidFor.toDomain(), Patterns: patterns,
	}, nil
}

// optionalPeriod tells an absent validFor (leave alone) from a null or an object (replace).
type optionalPeriod struct {
	set   bool
	value *periodDTO
}

func (o *optionalPeriod) UnmarshalJSON(b []byte) error {
	o.set = true
	return json.Unmarshal(b, &o.value)
}

// patchDTO is Promotion_Update, a JSON merge patch: an absent field is left alone, validFor null
// opens both ends and a pattern list replaces the current one.
type patchDTO struct {
	Name            *string        `json:"name"`
	Description     *string        `json:"description"`
	PromotionType   *string        `json:"promotionType"`
	LifecycleStatus *string        `json:"lifecycleStatus"`
	ValidFor        optionalPeriod `json:"validFor"`
	Pattern         *[]patternDTO  `json:"pattern"`
}

func (p patchDTO) toDomain() (domain.Patch, error) {
	out := domain.Patch{Name: p.Name, Description: p.Description, PromotionType: p.PromotionType, LifecycleStatus: p.LifecycleStatus}
	if p.ValidFor.set {
		v := p.ValidFor.value.toDomain()
		out.ValidFor = &v
	}
	if p.Pattern != nil {
		patterns, err := patternsToDomain(*p.Pattern)
		if err != nil {
			return out, err
		}
		out.Patterns = &patterns
	}
	return out, nil
}

// fromDomain is the TMF representation of a promotion. The criteria are always empty (the subset is
// unconditional) and the patterns carry no validFor.
func fromDomain(p *domain.Promotion) promotionDTO {
	out := promotionDTO{
		ID: p.ID, Href: href(p.ID), Name: p.Name, Description: p.Description, PromotionType: p.PromotionType,
		LifecycleStatus: p.LifecycleStatus, LastUpdate: utc(&p.LastUpdate), Type: "Promotion",
		Pattern: make([]patternDTO, len(p.Patterns)),
	}
	if v := p.ValidFor; v.StartDateTime != nil || v.EndDateTime != nil {
		out.ValidFor = &periodDTO{StartDateTime: v.StartDateTime, EndDateTime: v.EndDateTime}
	}
	for i, pt := range p.Patterns {
		dto := patternDTO{Name: pt.Name, Description: pt.Description, Priority: pt.Priority,
			CriteriaGroup: []groupDTO{}, Action: make([]actionDTO, len(pt.Actions))}
		for j, a := range pt.Actions {
			dto.Action[j] = actionDTO{ActionType: a.Type, ActionValue: a.Value}
			if a.OfferingID != "" {
				dto.Action[j].ActionEntityRef = &entityRef{ID: a.OfferingID, ReferredType: domain.ReferredTypeOffering}
			}
		}
		out.Pattern[i] = dto
	}
	return out
}
