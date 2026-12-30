package handler

import (
	"time"

	"tmf/services/product-configurator/internal/core/domain"
)

type selector struct {
	Offering string `json:"offering,omitempty"`
	Category string `json:"category,omitempty"`
}

// policyRule is a rule of a policy: ruleType is requires, excludes or maxQuantity; subject (and
// target for requires and excludes) pick offerings by name or id, or by category name; max is the
// quantity limit of maxQuantity; message replaces the generated violation message.
type policyRule struct {
	RuleType string    `json:"ruleType"`
	Subject  selector  `json:"subject"`
	Target   *selector `json:"target,omitempty"`
	Max      int       `json:"max,omitempty"`
	Message  string    `json:"message,omitempty"`
}

// policy is the TMF644-style representation of a stored policy.
type policy struct {
	ID              string       `json:"id,omitempty"`
	Href            string       `json:"href,omitempty"`
	Type            string       `json:"@type,omitempty"`
	Name            string       `json:"name"`
	Description     string       `json:"description,omitempty"`
	LifecycleStatus string       `json:"lifecycleStatus,omitempty"`
	Version         string       `json:"version,omitempty"`
	LastUpdate      *time.Time   `json:"lastUpdate,omitempty"`
	PolicyRule      []policyRule `json:"policyRule"`
	// Warning is set on the answer to a create or a patch only: rule references the catalog lacks.
	Warning []string `json:"warning,omitempty"`
}

// policyPatch is a merge patch: an absent field stays as it is.
type policyPatch struct {
	Name            *string       `json:"name"`
	Description     *string       `json:"description"`
	LifecycleStatus *string       `json:"lifecycleStatus"`
	PolicyRule      *[]policyRule `json:"policyRule"`
}

func (r policyRule) toDomain() domain.Rule {
	out := domain.Rule{Type: r.RuleType, Subject: domain.Selector(r.Subject), Max: r.Max, Message: r.Message}
	if r.Target != nil {
		out.Target = domain.Selector(*r.Target)
	}
	return out
}

func rulesToDomain(rs []policyRule) []domain.Rule {
	out := make([]domain.Rule, len(rs))
	for i, r := range rs {
		out[i] = r.toDomain()
	}
	return out
}

func fromDomain(p domain.Policy) policy {
	updated := p.UpdatedAt
	out := policy{
		ID: p.ID, Href: BasePath + "/" + p.ID, Type: "Policy", Name: p.Name, Description: p.Description,
		LifecycleStatus: p.Status, Version: itoa(p.Version), LastUpdate: &updated,
		PolicyRule: make([]policyRule, len(p.Rules)),
	}
	for i, r := range p.Rules {
		out.PolicyRule[i] = policyRule{RuleType: r.Type, Subject: selector(r.Subject), Max: r.Max, Message: r.Message}
		if r.Target != (domain.Selector{}) {
			t := selector(r.Target)
			out.PolicyRule[i].Target = &t
		}
	}
	return out
}

// checkRequest is the body of POST checkProductConfiguration. quantity is optional (default 1).
type checkRequest struct {
	ConfigurationItem []struct {
		ProductOffering struct {
			ID string `json:"id"`
		} `json:"productOffering"`
		Quantity *int `json:"quantity"`
	} `json:"configurationItem"`
}

type offeringRef struct {
	ID string `json:"id"`
}

// violation is one reason a configuration is refused; policy is absent for a catalog reason.
type violation struct {
	Type            string        `json:"@type"`
	Code            string        `json:"code"`
	Message         string        `json:"message"`
	Policy          *policyRef    `json:"policy,omitempty"`
	ProductOffering []offeringRef `json:"productOffering"`
}

type policyRef struct {
	ID        string `json:"id"`
	Href      string `json:"href"`
	RuleIndex int    `json:"ruleIndex"`
}

// checkResponse is the CheckProductConfiguration result: state is valid or invalid. It is
// computed per request and not stored, so it has no id or href.
type checkResponse struct {
	Type      string      `json:"@type"`
	State     string      `json:"state"`
	Violation []violation `json:"violation"`
}

func toViolation(v domain.Violation) violation {
	out := violation{Type: "ConfigurationViolation", Code: v.Code, Message: v.Message, ProductOffering: make([]offeringRef, len(v.Offerings))}
	for i, id := range v.Offerings {
		out.ProductOffering[i] = offeringRef{ID: id}
	}
	if v.PolicyID != "" {
		out.Policy = &policyRef{ID: v.PolicyID, Href: BasePath + "/" + v.PolicyID, RuleIndex: v.RuleIndex}
	}
	return out
}
