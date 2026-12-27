// Package giscontract is the contract test of ports.GIS: the behaviour docs/interfaces/external/gis.md
// requires of every adapter, as a check any adapter's tests can run. The stand-in passes it in
// internal/adapter/gis, and a real provider's adapter must pass it too, against the provider's
// sandbox in staging, with a fixture of addresses the sandbox knows.
package giscontract

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports"
)

// Fixture names addresses the provider under test is known to answer in a certain way. All are
// valid and normalized.
type Fixture struct {
	// Served is an address the provider serves.
	Served domain.Address
	// Unserved is a valid address the provider does not serve.
	Unserved domain.Address
	// Ranged is an address without a house number on a street the provider holds ranges for.
	Ranged domain.Address
	// UnknownStreet is an address on a street the provider knows nothing of.
	UnknownStreet domain.Address
}

// Check runs the contract against g and returns every violation, none when g conforms.
func Check(ctx context.Context, g ports.GIS, f Fixture) []string {
	var v []string
	add := func(format string, args ...any) { v = append(v, fmt.Sprintf(format, args...)) }

	served, err := g.Coverage(ctx, f.Served)
	switch {
	case err != nil:
		add("Coverage of a served address failed: %v", err)
	case !served.Served:
		add("Coverage of a served address says not served (reason %q)", served.Reason)
	case served.Zone == "" || served.Technology == "":
		add("a served address needs a zone and a technology, got %q and %q", served.Zone, served.Technology)
	case served.Reason != "":
		add("a served address has no reason, got %q", served.Reason)
	}

	if again, err := g.Coverage(ctx, f.Served); err != nil || !reflect.DeepEqual(again, served) {
		add("asking again about the same address must give the same answer: %+v, %v then %+v", served, err, again)
	}

	unserved, err := g.Coverage(ctx, f.Unserved)
	switch {
	case err != nil:
		add("an unserved address is an answer, not an error: %v", err)
	case unserved.Served:
		add("Coverage of an unserved address says served")
	case unserved.Reason != domain.ReasonOutOfFootprint:
		add("an unserved address has the reason %q, got %q", domain.ReasonOutOfFootprint, unserved.Reason)
	case unserved.Zone != "" || unserved.Technology != "":
		add("an unserved address has no zone or technology, got %q and %q", unserved.Zone, unserved.Technology)
	}

	ranges, err := g.StreetRanges(ctx, f.Ranged)
	switch {
	case err != nil:
		add("StreetRanges of a known street failed: %v", err)
	case len(ranges) == 0:
		add("StreetRanges of a known street returned no range")
	}
	for _, r := range ranges {
		if msg := badRange(r); msg != "" {
			add("range %+v: %s", r, msg)
		}
	}

	if none, err := g.StreetRanges(ctx, f.UnknownStreet); err != nil || len(none) != 0 {
		add("StreetRanges of an unknown street must return nothing and no error, got %d ranges, %v", len(none), err)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := g.Coverage(cancelled, f.Served); !errors.Is(err, context.Canceled) {
		add("Coverage must fail with the context's error when the context is cancelled, got %v", err)
	}
	if _, err := g.StreetRanges(cancelled, f.Ranged); !errors.Is(err, context.Canceled) {
		add("StreetRanges must fail with the context's error when the context is cancelled, got %v", err)
	}
	return v
}

// badRange says what is wrong with a range, empty when nothing is.
func badRange(r domain.Range) string {
	switch r.Parity {
	case domain.ParityAll, domain.ParityOdd, domain.ParityEven:
	default:
		return "parity must be all, odd or even"
	}
	if !r.Whole && (r.From < 0 || r.From > r.To) {
		return "a numbered range runs from a non-negative number up to a number not below it"
	}
	return ""
}

// Reporter is the part of *testing.T Run needs.
type Reporter interface {
	Helper()
	Error(args ...any)
}

// Run reports every violation Check finds to t, which a *testing.T fails on.
func Run(t Reporter, g ports.GIS, f Fixture) {
	t.Helper()
	for _, msg := range Check(context.Background(), g, f) {
		t.Error(msg)
	}
}
