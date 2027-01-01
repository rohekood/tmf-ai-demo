package domain

import (
	"errors"
	"slices"
)

// ErrBadRanking: a ranker answered an order that names an id that is not a candidate, or names
// one twice. The rule order is used instead.
var ErrBadRanking = errors.New("ranking names an unknown or repeated offering")

// RankCandidate is one rule candidate as a ranker sees it: the offering id, its categories and
// price, and the rule that produced it. It carries no customer data.
type RankCandidate struct {
	ID         string
	Categories []string
	Type       string
	Rule       string
	Price      float64
	Currency   string
}

// RankRequest is everything a ranker may receive. The privacy boundary is this struct: the
// customer's tier, the categories (not the ids) of what the customer holds, and the candidate
// offerings. No customer id, name, contact data or address is ever part of it.
type RankRequest struct {
	Tier           string
	HeldCategories []string
	Candidates     []RankCandidate
}

// NewRankRequest builds the request for the candidate items, given the input they came from.
func NewRankRequest(in Input, items []Item) RankRequest {
	req := RankRequest{Tier: in.Customer.Tier, Candidates: make([]RankCandidate, 0, len(items))}
	for _, o := range in.Catalog {
		if slices.Contains(in.Owned, o.ID) {
			req.HeldCategories = append(req.HeldCategories, o.Categories...)
		}
	}
	slices.Sort(req.HeldCategories)
	req.HeldCategories = slices.Compact(req.HeldCategories)
	for _, it := range items {
		o := it.Offering
		req.Candidates = append(req.Candidates, RankCandidate{
			ID: o.ID, Categories: o.Categories, Type: it.Type, Rule: it.Rule, Price: o.Recurring, Currency: o.Currency,
		})
	}
	return req
}

// Reorder returns items in the order of ids. An id that is not an item, or repeated, is
// ErrBadRanking; an item the ranking leaves out keeps its rule position after the ranked ones.
// A ranker can only reorder: it can never add an offering the rules did not produce.
func Reorder(items []Item, ids []string) ([]Item, error) {
	byID := make(map[string]Item, len(items))
	for _, it := range items {
		byID[it.Offering.ID] = it
	}
	out := make([]Item, 0, len(items))
	for _, id := range ids {
		it, ok := byID[id]
		if !ok {
			return nil, ErrBadRanking
		}
		delete(byID, id)
		out = append(out, it)
	}
	for _, it := range items {
		if _, left := byID[it.Offering.ID]; left {
			out = append(out, it)
		}
	}
	return out, nil
}
