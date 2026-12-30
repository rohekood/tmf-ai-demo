package domain

import (
	"slices"
	"strconv"
)

// MaxAlternatives bounds the alternatives a validation lists, so a long street never makes a
// long answer (or a long stored row).
const MaxAlternatives = 5

// Parities of a gazetteer range: the sides of the street it covers.
const (
	ParityAll  = "all"
	ParityOdd  = "odd"
	ParityEven = "even"
)

// Range is one gazetteer entry of a street as far as validation needs it: the street as a whole
// (Whole, no numbers) or the house numbers From to To (inclusive) on the side Parity names.
type Range struct {
	Whole    bool
	From, To int
	Parity   string
}

// first returns the lowest house number of the range that is on its side of the street. House
// number 0 is never offered (a range that starts at 0 offers its first number from 1 on): real
// streets are numbered from 1, so 0 is no address a client could pick.
func (r Range) first() (int, bool) {
	n := max(r.From, 1)
	if (r.Parity == ParityOdd && n%2 == 0) || (r.Parity == ParityEven && n%2 != 0) {
		n++
	}
	return n, n <= r.To
}

// MissingNumber is the failure a partial result reports for the house number.
var MissingNumber = Failure{Field: "number", Reason: "is required: the street is served by house number ranges"}

// IncompleteNumber decides whether a valid address is only partially specified: it has no usable
// house number (empty, or not starting with a digit), the gazetteer knows its street in its city
// (ranges is not empty) and no entry covers the whole street, so the number decides which entry
// applies and the address cannot be placed without it. An address whose street the gazetteer
// does not know is never partial (nothing says what is missing), nor one a whole-street entry
// covers whatever its number.
func IncompleteNumber(a Address, ranges []Range) bool {
	if _, ok := HouseNumber(a.Number); ok || len(ranges) == 0 {
		return false
	}
	return !slices.ContainsFunc(ranges, func(r Range) bool { return r.Whole })
}

// Alternatives returns the addresses a client can pick from to complete a: the submitted address
// with the lowest house number of each range of the street, ascending, each number once, at most
// MaxAlternatives. The order depends only on the numbers, not on the order the ranges came in.
func Alternatives(a Address, ranges []Range) []Address {
	var numbers []int
	for _, r := range ranges {
		if n, ok := r.first(); ok && !r.Whole {
			numbers = append(numbers, n)
		}
	}
	slices.Sort(numbers)
	numbers = slices.Compact(numbers)
	if len(numbers) > MaxAlternatives {
		numbers = numbers[:MaxAlternatives]
	}
	var out []Address
	for _, n := range numbers {
		alt := a
		alt.Number = strconv.Itoa(n)
		out = append(out, alt)
	}
	return out
}
