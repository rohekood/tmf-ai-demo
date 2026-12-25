// Package domain holds the rules of the Geographic Address service: what a valid address is and
// which valid addresses the network serves. It has no I/O, so every rule is a plain function.
package domain

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"
)

// ErrUnknownAddress is returned when an address id does not name a valid address.
var ErrUnknownAddress = errors.New("unknown address")

// maxFieldLen bounds every free-text field.
const maxFieldLen = 200

// zipPattern accepts postal codes of 3 to 10 characters: letters, digits, spaces and hyphens,
// starting and ending with a letter or digit (covers 10115, SW1A 1AA, 1017-AB).
var zipPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 -]{1,8}[A-Za-z0-9]$`)

// Address is a service location. The JSON tags are the shape the qualification service sends.
type Address struct {
	Street  string `json:"street"`
	Number  string `json:"number,omitempty"`
	City    string `json:"city"`
	Zip     string `json:"zip,omitempty"`
	Country string `json:"country,omitempty"`
}

// Failure names one field of an address that failed validation.
type Failure struct {
	Field  string `json:"field"`
	Reason string `json:"reason"`
}

// Normalize returns the address with surrounding whitespace removed from every field.
func (a Address) Normalize() Address {
	return Address{
		Street:  strings.TrimSpace(a.Street),
		Number:  strings.TrimSpace(a.Number),
		City:    strings.TrimSpace(a.City),
		Zip:     strings.TrimSpace(a.Zip),
		Country: strings.TrimSpace(a.Country),
	}
}

// Validate checks a normalized address and returns every failure; an empty result means valid.
// Street and city are required; number, zip and country are optional, and a zip that is present
// must look like a postal code.
func Validate(a Address) []Failure {
	var out []Failure
	out = checkText(out, "street", a.Street, true)
	out = checkText(out, "city", a.City, true)
	out = checkText(out, "number", a.Number, false)
	out = checkText(out, "country", a.Country, false)
	if a.Zip != "" && !zipPattern.MatchString(a.Zip) {
		out = append(out, Failure{Field: "zip", Reason: "is not a valid postal code"})
	}
	return out
}

func checkText(out []Failure, field, value string, required bool) []Failure {
	switch {
	case value == "" && required:
		return append(out, Failure{Field: field, Reason: "is required"})
	case utf8.RuneCountInString(value) > maxFieldLen:
		return append(out, Failure{Field: field, Reason: "is too long"})
	}
	return out
}

// ID returns the address's identifier. The service keeps no address table: the id is the
// address itself, encoded, so any replica can retrieve what another validated (DecodeID).
func ID(a Address) string {
	raw, _ := json.Marshal(a) // a struct of strings always marshals
	return base64.RawURLEncoding.EncodeToString(raw)
}

// DecodeID is the inverse of ID. An id that does not decode to a valid address is unknown.
func DecodeID(id string) (Address, error) {
	raw, err := base64.RawURLEncoding.DecodeString(id)
	if err != nil {
		return Address{}, ErrUnknownAddress
	}
	var a Address
	if err := json.Unmarshal(raw, &a); err != nil {
		return Address{}, ErrUnknownAddress
	}
	if a != a.Normalize() || len(Validate(a)) > 0 {
		return Address{}, ErrUnknownAddress
	}
	return a, nil
}
