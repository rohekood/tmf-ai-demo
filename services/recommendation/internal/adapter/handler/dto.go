package handler

import (
	"strconv"

	"tmf/services/recommendation/internal/core/domain"
)

// queryRequest is the body of POST queryProductRecommendation. Limit is an extension (default 5,
// 1 to 20); the other TMF680 query fields (channel, context, ...) are accepted and ignored.
type queryRequest struct {
	RelatedParty []relatedParty `json:"relatedParty"`
	Limit        *int           `json:"limit"`
}

type relatedParty struct {
	ID   string `json:"id"`
	Role string `json:"role,omitempty"`
}

// queryResponse is the TMF680 QueryProductRecommendation resource. It is computed per request and
// not stored, so it has no href and cannot be retrieved afterwards.
type queryResponse struct {
	ID           string               `json:"id"`
	Type         string               `json:"@type"`
	RelatedParty []relatedParty       `json:"relatedParty"`
	Items        []recommendationItem `json:"recommendationItem"`
}

// recommendationItem is a TMF680 recommendation item. recommendationType, reasonCode, reason and
// recurringPrice are extensions: the TMF resource carries the offering and its priority.
type recommendationItem struct {
	ID                 string          `json:"id"`
	Type               string          `json:"@type"`
	Priority           int             `json:"priority"`
	ProductOffering    offeringRef     `json:"productOffering"`
	RecommendationType string          `json:"recommendationType"`
	ReasonCode         string          `json:"reasonCode"`
	Reason             string          `json:"reason"`
	RecurringPrice     *recurringPrice `json:"recurringPrice,omitempty"`
}

type offeringRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type recurringPrice struct {
	Value float64 `json:"value"`
	Unit  string  `json:"unit"`
}

func toItem(priority int, it domain.Item) recommendationItem {
	out := recommendationItem{
		ID: strconv.Itoa(priority), Type: itemType, Priority: priority,
		ProductOffering:    offeringRef{ID: it.Offering.ID, Name: it.Offering.Name},
		RecommendationType: it.Type, ReasonCode: it.Rule, Reason: it.Reason,
	}
	if it.Offering.Currency != "" {
		out.RecurringPrice = &recurringPrice{Value: it.Offering.Recurring, Unit: it.Offering.Currency}
	}
	return out
}

// apiError is the TMF error body.
type apiError struct {
	Code    string `json:"code"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Status  string `json:"status"`
}
