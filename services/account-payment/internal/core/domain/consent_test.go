package domain

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

var issued = time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

func TestConsentRequestValidate(t *testing.T) {
	ok := ConsentRequest{CustomerID: "c", PaymentMethodRef: "tok_1", TextVersion: "recurring-charge-v1", Channel: ChannelWeb, OrderID: "o-1"}
	assert.NoError(t, ok.Validate())
	for name, mutate := range map[string]func(*ConsentRequest){
		"no method":         func(r *ConsentRequest) { r.PaymentMethodRef = "" },
		"method with blank": func(r *ConsentRequest) { r.PaymentMethodRef = "a b" },
		"method too long":   func(r *ConsentRequest) { r.PaymentMethodRef = strings.Repeat("a", 101) },
		"erased ref":        func(r *ConsentRequest) { r.PaymentMethodRef = "erased" },
		"erased ref form":   func(r *ConsentRequest) { r.PaymentMethodRef = "erased:tok_1" },
		"card number":       func(r *ConsentRequest) { r.PaymentMethodRef = "4242424242424242" },
		"no text version":   func(r *ConsentRequest) { r.TextVersion = "" },
		"text version bad":  func(r *ConsentRequest) { r.TextVersion = "v 1" },
		"text version long": func(r *ConsentRequest) { r.TextVersion = strings.Repeat("a", 65) },
		"channel":           func(r *ConsentRequest) { r.Channel = "post" },
		"order id blank":    func(r *ConsentRequest) { r.OrderID = "o 1" },
		"order id too long": func(r *ConsentRequest) { r.OrderID = strings.Repeat("a", 256) },
		"no customer":       func(r *ConsentRequest) { r.CustomerID = " " },
	} {
		r := ok
		mutate(&r)
		assert.ErrorIs(t, r.Validate(), ErrInvalid, name)
	}
	for _, ch := range []string{ChannelWeb, ChannelMobile, ChannelAgent} {
		r := ok
		r.Channel = ch
		assert.NoError(t, r.Validate(), ch)
	}
	r := ok
	r.OrderID = ""
	assert.NoError(t, r.Validate(), "a consent outside an order")
	for _, token := range []string{"erasedtoken", "erased_1", "erasedX", "Erased:tok_1", "pm_erased"} {
		r := ok
		r.PaymentMethodRef = token
		assert.NoError(t, r.Validate(), token+": only the form erasure writes is refused")
	}
}

func TestNewConsentIsActiveAndStoredPrecision(t *testing.T) {
	c := NewConsent("id", "acc", ConsentRequest{PaymentMethodRef: "tok", TextVersion: "v1", Channel: ChannelWeb, OrderID: " o "}, issued.Add(123*time.Nanosecond))
	assert.True(t, c.Active())
	assert.Equal(t, issued, c.GivenAt)
	assert.Equal(t, "o", c.OrderID)
	c.WithdrawnAt = issued
	assert.False(t, c.Active())
}

func TestConsentFor(t *testing.T) {
	standing := Consent{GivenAt: issued.Add(-time.Hour)}
	withdrawn := Consent{GivenAt: issued.Add(-2 * time.Hour), WithdrawnAt: issued.Add(time.Hour)}
	late := Consent{GivenAt: issued.Add(time.Hour)}
	for name, tc := range map[string]struct {
		consents []Consent
		want     error
	}{
		"none":                      {nil, ErrNoConsent},
		"standing before the bill":  {[]Consent{standing}, nil},
		"exactly the margin before": {[]Consent{{GivenAt: issued.Add(-ConsentClockSkew)}}, nil},
		// A consent given after the bill by the other clock's skew must never cover it.
		"just inside the margin":    {[]Consent{{GivenAt: issued.Add(-ConsentClockSkew + time.Nanosecond)}}, ErrConsentAfterBill},
		"given at the issue time":   {[]Consent{{GivenAt: issued}}, ErrConsentAfterBill},
		"a second after the bill":   {[]Consent{{GivenAt: issued.Add(time.Second)}}, ErrConsentAfterBill},
		"withdrawn":                 {[]Consent{withdrawn}, ErrConsentWithdrawn},
		"only after the bill":       {[]Consent{late}, ErrConsentAfterBill},
		"withdrawn and one after":   {[]Consent{withdrawn, late}, ErrConsentWithdrawn},
		"a new one covers the bill": {[]Consent{withdrawn, standing}, nil},
		"order does not matter":     {[]Consent{late, standing}, nil},
	} {
		assert.ErrorIs(t, ConsentFor(tc.consents, issued), tc.want, name)
		if tc.want == nil {
			assert.NoError(t, ConsentFor(tc.consents, issued), name)
		}
	}
}
