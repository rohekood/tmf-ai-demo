// Package paymenttoken is the platform's one definition of a payment-method token: the opaque id a
// payment provider's hosted capture issues for a customer's card or wallet (docs/interfaces/external/
// payment-gateway.md, section 2.1). The BFF, the checkout saga and Account Payment share it, so a
// token is refused, and logged, the same way at every hop.
//
// A token is not card data: it names a method the provider holds, and the platform never sees the
// card (PCI DSS scope stays with the provider). It is still sensitive, because anybody who holds it
// can ask the provider to charge that method on our account: it is never logged in full (Mask) and a
// value that looks like a card number is refused outright (ErrCardNumber), so a raw PAN that reaches
// the API by mistake does not travel on.
package paymenttoken

import "errors"

const (
	// MinLen and MaxLen bound a token. MaxLen is the longest id the gateway port takes
	// (domain.maxMethodID of Account Payment); MinLen keeps out the placeholders ("tok", "1") a real
	// provider never issues.
	MinLen = 8
	MaxLen = 100
)

var (
	// ErrMissing: no token was given.
	ErrMissing = errors.New("payment method token is missing")
	// ErrMalformed: the token is not 8-100 characters of letters, digits and _ . : -.
	ErrMalformed = errors.New("payment method token is malformed")
	// ErrCardNumber: the token is a run of 12-19 digits, the shape of a card number (PAN).
	ErrCardNumber = errors.New("payment method token looks like a card number")
)

// Validate checks the shape of a token. The error never carries the token.
func Validate(token string) error {
	if token == "" {
		return ErrMissing
	}
	if len(token) < MinLen || len(token) > MaxLen {
		return ErrMalformed
	}
	for _, c := range token {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
		case c == '_', c == '.', c == ':', c == '-':
		default:
			return ErrMalformed
		}
	}
	if LooksLikeCardNumber(token) {
		return ErrCardNumber
	}
	return nil
}

// LooksLikeCardNumber reports whether s is 12-19 digits, with or without "-" between them: the
// shape of a card number (PAN). Account Payment applies it to any method id, whatever else it
// accepts there.
func LooksLikeCardNumber(s string) bool {
	digits := 0
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c == '-':
		default:
			return false
		}
	}
	return digits >= 12 && digits <= 19
}

// Mask is what may be logged of a token: at most a quarter of it at each end, in the middle "***",
// so the length is not given away either. It is safe on any input, valid or not. A token shorter
// than 4 characters is masked entirely.
func Mask(token string) string {
	if token == "" {
		return ""
	}
	k := min(len(token)/4, 4) // 0 for a token of under 4 characters: nothing but "***" is shown
	return token[:k] + "***" + token[len(token)-k:]
}
