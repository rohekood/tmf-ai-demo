package domain

import (
	"errors"
	"regexp"
	"strings"
	"time"

	"tmf/pkg/paymenttoken"
)

// Consent is a customer's agreement that the platform may charge a payment method automatically,
// without the customer present, for bills issued while it stands (the mandate of a
// merchant-initiated transaction, PSD2/SCA). It is the proof of that agreement: which customer's
// account, which payment method, which version of the text the customer saw, when, through which
// channel and on which order. A consent is never deleted or changed; a withdrawal sets WithdrawnAt.
type Consent struct {
	ID        string
	AccountID string
	// PaymentMethodRef is the provider's token of the method the customer agreed to be charged with:
	// the value Payment.PaymentMethodID holds for the checkout payment.
	PaymentMethodRef string
	// TextVersion is the id of the version of the consent text the customer agreed to.
	TextVersion string
	// Channel is where the agreement was given (ConsentChannels).
	Channel string
	// OrderID is the product order the consent was given on; empty for a consent given outside one.
	OrderID string
	// GivenAt is the server's clock when the agreement was recorded, never a client's value.
	GivenAt time.Time
	// WithdrawnAt is when the customer withdrew it; the zero time while it stands.
	WithdrawnAt time.Time
	// CustomerID is the customer of the account. It is not stored on the consent: the use cases fill
	// it on what they return, so a caller can check whose record it is.
	CustomerID string
}

// Active reports whether the consent still stands.
func (c Consent) Active() bool { return c.WithdrawnAt.IsZero() }

// Channels a consent can be given through.
const (
	ChannelWeb    = "web"
	ChannelMobile = "mobile"
	ChannelAgent  = "agent"
)

// ErasedMethodPrefix is the word erasure writes in place of a method ref ("erased:<consent id>"). A
// consent may not name it or anything of the form "erased:...", but a token that merely starts with
// the same letters (a provider's token formats never do, and one that did must still work) is a
// method like any other: the guard is the exact word or the word and a colon, case sensitive like
// the value erasure writes.
const ErasedMethodPrefix = "erased"

const maxTextVersion = 64

var textVersionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ConsentRequest is what records a consent: the customer (whose billing account it is given on), the
// method, the text version, the channel and the order.
type ConsentRequest struct {
	CustomerID       string
	PaymentMethodRef string
	TextVersion      string
	Channel          string
	OrderID          string
}

// Validate refuses a consent that cannot be proof of anything. The method ref is held to the same
// rules as a payment's (never a card number).
func (r ConsentRequest) Validate() error {
	switch {
	case r.PaymentMethodRef == "" || len(r.PaymentMethodRef) > maxMethodID || !printable(r.PaymentMethodRef):
		return invalid("paymentMethod.id must be 1-%d visible ASCII characters", maxMethodID)
	case r.PaymentMethodRef == ErasedMethodPrefix || strings.HasPrefix(r.PaymentMethodRef, ErasedMethodPrefix+":"):
		return invalid("paymentMethod.id is the form erasure writes, never a method a consent can name")
	case paymenttoken.LooksLikeCardNumber(r.PaymentMethodRef):
		return invalid("paymentMethod.id must be the provider's token for the method, never a card number")
	case len(r.TextVersion) > maxTextVersion || !textVersionPattern.MatchString(r.TextVersion):
		return invalid("consentText.id must be 1-%d characters of letters, digits, dot, dash and underscore", maxTextVersion)
	case r.Channel != ChannelWeb && r.Channel != ChannelMobile && r.Channel != ChannelAgent:
		return invalid("channel must be one of %s, %s, %s", ChannelWeb, ChannelMobile, ChannelAgent)
	case len(r.OrderID) > maxID || !printable(r.OrderID):
		return invalid("order.id must be at most %d visible ASCII characters", maxID)
	}
	_, err := CleanCustomerID(r.CustomerID)
	return err
}

// NewConsent builds the consent recorded now on the account.
func NewConsent(id, accountID string, r ConsentRequest, now time.Time) Consent {
	return Consent{ID: id, AccountID: accountID, PaymentMethodRef: r.PaymentMethodRef,
		TextVersion: r.TextVersion, Channel: r.Channel, OrderID: strings.TrimSpace(r.OrderID), GivenAt: stored(now)}
}

// The refusals of a collection for want of a consent. Each is a definite answer (asking again
// cannot succeed until the customer agrees again) and names its case; Billing records the bill as
// skipped with the code, never as failed.
var (
	// ErrNoConsent: the customer never agreed to be charged with the payment method on file.
	ErrNoConsent = errors.New("the customer has not agreed to recurring charges with the payment method on file")
	// ErrConsentWithdrawn: the customer agreed before the bill was issued and has withdrawn it.
	ErrConsentWithdrawn = errors.New("the customer withdrew the agreement to recurring charges")
	// ErrConsentAfterBill: the customer agreed only after the bill was issued, and a bill issued before
	// the agreement is never charged automatically.
	ErrConsentAfterBill = errors.New("the bill was issued before the customer agreed to recurring charges")
)

// ConsentClockSkew is the margin between the two clocks a consent is judged on: the bill's issue
// time is Billing's clock (bills.bill_date) and a consent's time is this service's clock (given_at),
// and the two hosts may differ by seconds. A consent covers a bill only when it was given at least
// this long before the bill was issued, so a consent given after the bill is never taken for one
// given before it, whichever clock runs ahead. The price is a consent given within the margin before
// a bill not covering it (consentAfterBill, the safe side: a bill the customer had not agreed to is
// never charged automatically). Rejected: a tolerance the other way (the bill could be charged on
// a consent that postdates it) and comparing on one clock (Billing cannot read the consent, and
// this service does not know when the bill was issued, only what Billing says).
const ConsentClockSkew = 10 * time.Second

// ConsentFor decides whether a bill issued at issuedAt may be charged off session with a method
// whose consents are given (all consents of the account for that method, in any order). A consent
// covers the bill when it was given at least ConsentClockSkew before the issue time and has not been withdrawn, whenever
// the withdrawal was: a withdrawal stops every later charge, including that of a bill already issued.
// The error says which case it is (ErrNoConsent, ErrConsentWithdrawn, ErrConsentAfterBill); when
// several apply the one closest to a covering consent wins: withdrawn before after-the-bill before
// none.
func ConsentFor(consents []Consent, issuedAt time.Time) error {
	var withdrawn, late bool
	for _, c := range consents {
		switch {
		case c.GivenAt.After(issuedAt.Add(-ConsentClockSkew)):
			late = true
		case c.Active():
			return nil
		default:
			withdrawn = true
		}
	}
	switch {
	case withdrawn:
		return ErrConsentWithdrawn
	case late:
		return ErrConsentAfterBill
	}
	return ErrNoConsent
}
