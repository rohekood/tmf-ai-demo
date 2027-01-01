// Package domain holds the rules of the Geographic Address service: what a valid address is and
// which valid addresses the network serves. It has no I/O, so every rule is a plain function.
package domain

import (
	"errors"
	"regexp"
	"strings"
	"unicode"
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

// HasControl reports whether s holds a control character (Unicode category Cc: NUL, newline, tab,
// DEL and the rest). Postgres cannot store a NUL in text (SQLSTATE 22021), and none of the rest
// belongs in a street, a city or an id: the API refuses them with a 400 before anything is
// looked up or stored.
func HasControl(s string) bool {
	return strings.ContainsFunc(s, unicode.IsControl)
}

func checkText(out []Failure, field, value string, required bool) []Failure {
	switch {
	case value == "" && required:
		return append(out, Failure{Field: field, Reason: "is required"})
	case HasControl(value):
		// Behind the 400 of the REST API, for the geography query (RabbitMQ), which has no 400:
		// such an address is invalid, not an error that is retried for ever.
		return append(out, Failure{Field: field, Reason: "contains a control character"})
	case utf8.RuneCountInString(value) > maxFieldLen:
		return append(out, Failure{Field: field, Reason: "is too long"})
	}
	return out
}

// Erased says what an operator's erasure of an address deleted.
type Erased struct {
	// Addresses is 1 when the register row was deleted, else 0.
	Addresses int
	// Validations and Checks are the stored validations and checks deleted.
	Validations, Checks int
}

// None reports that nothing was deleted: the address was unknown, or already erased.
func (e Erased) None() bool { return e.Addresses+e.Validations+e.Checks == 0 }
