package domain

// Coverage is what the network offers at an address: the zone and the access technology. It is
// what a gazetteer entry holds and what the qualification answer carries.
type Coverage struct {
	Zone       string
	Technology string
}

// Serviceability is the answer of the GIS for a valid, normalized address: whether the network
// serves it and, when it does, the zone and access technology offered there; when it does not,
// the reason. The contract is docs/interfaces/external/gis.md.
type Serviceability struct {
	Served     bool
	Zone       string // set when served
	Technology string // set when served
	Reason     string // set when not served: ReasonOutOfFootprint
}

// maxHouseNumberDigits bounds the digits read from a house number, so the value always fits the
// 32-bit integer of the gazetteer's ranges.
const maxHouseNumberDigits = 9

// HouseNumber returns the number a house number starts with ("12" gives 12, "12a" and "12-14"
// give 12) and true, or false when it does not start with a digit (empty, "A", "Haus") or has
// more than nine of them. Such an address has no number to place in a street range, so only a
// whole-street gazetteer entry can cover it.
func HouseNumber(number string) (int, bool) {
	n, digits := 0, 0
	for _, r := range number {
		if r < '0' || r > '9' {
			break
		}
		if digits++; digits > maxHouseNumberDigits {
			return 0, false
		}
		n = n*10 + int(r-'0')
	}
	return n, digits > 0
}
