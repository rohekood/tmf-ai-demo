package domain_test

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/geo-address/internal/core/domain"
)

var (
	whole = domain.Range{Whole: true, Parity: "all"}
	odd   = domain.Range{From: 1, To: 99, Parity: "odd"}
	even  = domain.Range{From: 2, To: 98, Parity: "even"}
)

func TestIncompleteNumber(t *testing.T) {
	ranged := []domain.Range{odd, even}
	for name, tc := range map[string]struct {
		number string
		ranges []domain.Range
		want   bool
	}{
		"no number, street only has ranges":       {"", ranged, true},
		"non numeric number, ranges":              {"Haus", ranged, true},
		"a number":                                {"7", ranged, false},
		"a number with a suffix":                  {"7a", ranged, false},
		"a number beyond the ranges is not asked": {"500", ranged, false},
		"street unknown to the gazetteer":         {"", nil, false},
		"a whole-street entry covers it":          {"", []domain.Range{odd, whole}, false},
		"only a whole-street entry":               {"", []domain.Range{whole}, false},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, domain.IncompleteNumber(domain.Address{Street: "S", Number: tc.number, City: "C"}, tc.ranges))
		})
	}
}

func TestAlternativesAreTheLowestNumberOfEachRangeInAscendingOrder(t *testing.T) {
	a := domain.Address{Street: "Main St", City: "Berlin", Zip: "10115", Country: "DE"}
	// Given out of order: the answer does not depend on it.
	got := domain.Alternatives(a, []domain.Range{
		{From: 40, To: 60, Parity: "all"}, even, odd, whole,
		{From: 2, To: 20, Parity: "odd"},  // first odd number is 3
		{From: 1, To: 9, Parity: "even"},  // first even number is 2: the same as even's
		{From: 5, To: 5, Parity: "even"},  // no even number in 5..5
		{From: 41, To: 41, Parity: "all"}, // 41
	})
	var numbers []string
	for _, alt := range got {
		numbers = append(numbers, alt.Number)
		alt.Number = ""
		assert.Equal(t, a, alt, "an alternative is the submitted address with a number")
	}
	assert.Equal(t, []string{"1", "2", "3", "40", "41"}, numbers)
}

func TestAlternativesSkipHouseNumberZero(t *testing.T) {
	a := domain.Address{Street: "Zero St", City: "C"}
	numbers := func(ranges ...domain.Range) []string {
		var out []string
		for _, alt := range domain.Alternatives(a, ranges) {
			out = append(out, alt.Number)
		}
		return out
	}
	assert.Equal(t, []string{"1"}, numbers(domain.Range{From: 0, To: 4, Parity: "all"}))
	assert.Equal(t, []string{"1"}, numbers(domain.Range{From: 0, To: 4, Parity: "odd"}))
	assert.Equal(t, []string{"2"}, numbers(domain.Range{From: 0, To: 4, Parity: "even"}), "parity is kept: 2, not 0")
	assert.Empty(t, numbers(domain.Range{From: 0, To: 0, Parity: "all"}), "a range of only 0 offers nothing")
	assert.Empty(t, numbers(domain.Range{From: 0, To: 0, Parity: "even"}))
	assert.Equal(t, []string{"1"}, numbers(domain.Range{From: 0, To: 4, Parity: "all"}, domain.Range{From: 1, To: 9, Parity: "all"}), "no duplicate of the same lowest number")
}

func TestAlternativesAreBounded(t *testing.T) {
	for _, count := range []int{domain.MaxAlternatives - 1, domain.MaxAlternatives, domain.MaxAlternatives + 1, 10} {
		var ranges []domain.Range
		for n := count; n >= 1; n-- {
			ranges = append(ranges, domain.Range{From: n, To: n, Parity: "all"})
		}
		got := domain.Alternatives(domain.Address{Street: "S", City: "C"}, ranges)
		require.Len(t, got, min(count, domain.MaxAlternatives))
		assert.Equal(t, "1", got[0].Number)
		assert.Equal(t, strconv.Itoa(len(got)), got[len(got)-1].Number, "the lowest numbers are kept")
	}
}

func TestAlternativesWithoutNumberedRangesAreNone(t *testing.T) {
	assert.Empty(t, domain.Alternatives(domain.Address{Street: "S", City: "C"}, []domain.Range{whole}))
	assert.Empty(t, domain.Alternatives(domain.Address{Street: "S", City: "C"}, nil))
}
