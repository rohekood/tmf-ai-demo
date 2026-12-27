package giscontract_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports/giscontract"
)

var fixture = giscontract.Fixture{
	Served:        domain.Address{Street: "Main St", Number: "4", City: "Berlin"},
	Unserved:      domain.Address{Street: "Main St", Number: "4", City: "Nowhere"},
	Ranged:        domain.Address{Street: "Main St", City: "Berlin"},
	UnknownStreet: domain.Address{Street: "Side St", City: "Berlin"},
}

// conforming is a provider that follows the contract; each test breaks one thing about it.
type conforming struct {
	coverage func(context.Context, domain.Address) (domain.Serviceability, error)
	ranges   func(context.Context, domain.Address) ([]domain.Range, error)
}

func (c *conforming) Coverage(ctx context.Context, a domain.Address) (domain.Serviceability, error) {
	if c.coverage != nil {
		return c.coverage(ctx, a)
	}
	if err := ctx.Err(); err != nil {
		return domain.Serviceability{}, err
	}
	if a.City == "Nowhere" {
		return domain.Serviceability{Reason: domain.ReasonOutOfFootprint}, nil
	}
	return domain.Serviceability{Served: true, Zone: "Z", Technology: "GPON"}, nil
}

func (c *conforming) StreetRanges(ctx context.Context, a domain.Address) ([]domain.Range, error) {
	if c.ranges != nil {
		return c.ranges(ctx, a)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if a.Street == "Main St" {
		return []domain.Range{{Whole: true, Parity: domain.ParityAll}, {From: 1, To: 9, Parity: domain.ParityOdd}}, nil
	}
	return nil, nil
}

func violations(g *conforming) string {
	return strings.Join(giscontract.Check(context.Background(), g, fixture), "\n")
}

func TestAConformingProviderHasNoViolation(t *testing.T) {
	assert.Empty(t, violations(&conforming{}))
	giscontract.Run(t, &conforming{}, fixture)
}

type recorder struct{ errs []string }

func (r *recorder) Helper()        {}
func (r *recorder) Error(a ...any) { r.errs = append(r.errs, fmt.Sprint(a...)) }

func TestRunReportsEveryViolation(t *testing.T) {
	r := &recorder{}
	giscontract.Run(r, &conforming{coverage: func(context.Context, domain.Address) (domain.Serviceability, error) {
		return domain.Serviceability{}, errors.New("down")
	}}, fixture)
	assert.NotEmpty(t, r.errs)
}

func TestEveryViolationIsFound(t *testing.T) {
	served := domain.Serviceability{Served: true, Zone: "Z", Technology: "GPON"}
	notServed := domain.Serviceability{Reason: domain.ReasonOutOfFootprint}
	byCity := func(served, unserved domain.Serviceability, serr, uerr error) func(context.Context, domain.Address) (domain.Serviceability, error) {
		return func(ctx context.Context, a domain.Address) (domain.Serviceability, error) {
			if ctx.Err() != nil {
				return domain.Serviceability{}, ctx.Err()
			}
			if a.City == "Nowhere" {
				return unserved, uerr
			}
			return served, serr
		}
	}
	for name, tc := range map[string]struct {
		g    *conforming
		want string
	}{
		"served fails":         {&conforming{coverage: byCity(served, notServed, errors.New("x"), nil)}, "served address failed"},
		"served says no":       {&conforming{coverage: byCity(notServed, notServed, nil, nil)}, "says not served"},
		"served lacks zone":    {&conforming{coverage: byCity(domain.Serviceability{Served: true, Technology: "GPON"}, notServed, nil, nil)}, "needs a zone and a technology"},
		"served lacks tech":    {&conforming{coverage: byCity(domain.Serviceability{Served: true, Zone: "Z"}, notServed, nil, nil)}, "needs a zone and a technology"},
		"served has a reason":  {&conforming{coverage: byCity(domain.Serviceability{Served: true, Zone: "Z", Technology: "T", Reason: "x"}, notServed, nil, nil)}, "has no reason"},
		"unserved is an error": {&conforming{coverage: byCity(served, notServed, nil, errors.New("x"))}, "not an error"},
		"unserved says served": {&conforming{coverage: byCity(served, served, nil, nil)}, "says served"},
		"unserved no reason":   {&conforming{coverage: byCity(served, domain.Serviceability{}, nil, nil)}, "has the reason"},
		"unserved odd reason":  {&conforming{coverage: byCity(served, domain.Serviceability{Reason: "X"}, nil, nil)}, "has the reason"},
		"unserved has a zone":  {&conforming{coverage: byCity(served, domain.Serviceability{Zone: "Z", Reason: domain.ReasonOutOfFootprint}, nil, nil)}, "no zone or technology"},
		"unserved has a tech":  {&conforming{coverage: byCity(served, domain.Serviceability{Technology: "T", Reason: domain.ReasonOutOfFootprint}, nil, nil)}, "no zone or technology"},
		"answer changes":       {&conforming{coverage: flipping(served, notServed)}, "same answer"},
		"ignores cancellation": {&conforming{coverage: func(_ context.Context, a domain.Address) (domain.Serviceability, error) {
			return conformingAnswer(a), nil
		}}, "Coverage must fail"},
		"ranges fail":           {&conforming{ranges: func(context.Context, domain.Address) ([]domain.Range, error) { return nil, errors.New("x") }}, "known street failed"},
		"ranges empty":          {&conforming{ranges: func(context.Context, domain.Address) ([]domain.Range, error) { return nil, nil }}, "returned no range"},
		"ranges bad parity":     {&conforming{ranges: rangesOf(domain.Range{From: 1, To: 2, Parity: "x"})}, "parity must be"},
		"ranges backwards":      {&conforming{ranges: rangesOf(domain.Range{From: 5, To: 2, Parity: domain.ParityAll})}, "runs from"},
		"ranges negative":       {&conforming{ranges: rangesOf(domain.Range{From: -1, To: 2, Parity: domain.ParityAll})}, "runs from"},
		"unknown street fails":  {&conforming{ranges: rangesFor("Side St", nil, errors.New("x"))}, "unknown street"},
		"unknown street ranges": {&conforming{ranges: rangesFor("Side St", []domain.Range{{Whole: true, Parity: domain.ParityAll}}, nil)}, "unknown street"},
		"ranges ignore cancel": {&conforming{ranges: func(context.Context, domain.Address) ([]domain.Range, error) {
			return []domain.Range{{Whole: true, Parity: domain.ParityAll}}, nil
		}}, "StreetRanges must fail"},
	} {
		t.Run(name, func(t *testing.T) { assert.Contains(t, violations(tc.g), tc.want) })
	}
}

func conformingAnswer(a domain.Address) domain.Serviceability {
	if a.City == "Nowhere" {
		return domain.Serviceability{Reason: domain.ReasonOutOfFootprint}
	}
	return domain.Serviceability{Served: true, Zone: "Z", Technology: "GPON"}
}

// flipping answers the first question with first and every later one with then.
func flipping(first, then domain.Serviceability) func(context.Context, domain.Address) (domain.Serviceability, error) {
	n := 0
	return func(ctx context.Context, _ domain.Address) (domain.Serviceability, error) {
		if ctx.Err() != nil {
			return domain.Serviceability{}, ctx.Err()
		}
		if n++; n == 1 {
			return first, nil
		}
		return then, nil
	}
}

func rangesOf(r domain.Range) func(context.Context, domain.Address) ([]domain.Range, error) {
	return func(ctx context.Context, a domain.Address) ([]domain.Range, error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if a.Street == "Main St" {
			return []domain.Range{r}, nil
		}
		return nil, nil
	}
}

func rangesFor(street string, rs []domain.Range, err error) func(context.Context, domain.Address) ([]domain.Range, error) {
	return func(ctx context.Context, a domain.Address) ([]domain.Range, error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if a.Street == street {
			return rs, err
		}
		return []domain.Range{{Whole: true, Parity: domain.ParityAll}}, nil
	}
}
