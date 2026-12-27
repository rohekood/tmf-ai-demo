package config

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// PaymentProviderMock is the provider name of the mock hosted capture: a stand-in for the payment
// provider's card form that issues test tokens (services/self-service/ui MockCapture). It exists
// for tests, staging and local runs; the mock payment gateway in Account Payment (GATEWAY_PROVIDER)
// is the matching stand-in behind it.
const PaymentProviderMock = "mock"

// PaymentCapture is how the shop's browser captures a customer's payment method: which provider's
// hosted capture to load and with which publishable key. The browser asks the BFF
// (GET /api/payment/config), so there is one place to configure it. It must name the same provider
// as Account Payment's gateway (GATEWAY_PROVIDER): a token is only good at the provider that issued
// it.
type PaymentCapture struct {
	// Provider is PAYMENT_CAPTURE_PROVIDER, lower-case; unset is "mock".
	Provider string
	// PublishableKey is PAYMENT_CAPTURE_PUBLISHABLE_KEY: the provider's public, client-side key
	// (never a secret key; those stay in Account Payment's secret store). Required for a real
	// provider, unused by the mock.
	PublishableKey string
	// AllowMock is PAYMENT_CAPTURE_ALLOW_MOCK: says that running the mock capture where
	// APP_ENV=production is intended (a pilot that moves no real money).
	AllowMock    bool
	allowMockRaw string
}

var (
	paymentProviderPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	paymentKeyPattern      = regexp.MustCompile(`^[\x21-\x7e]{1,200}$`)
)

func loadPaymentCapture(get func(key, fallback string) string) PaymentCapture {
	p := PaymentCapture{
		Provider:       strings.ToLower(strings.TrimSpace(get("PAYMENT_CAPTURE_PROVIDER", ""))),
		PublishableKey: strings.TrimSpace(get("PAYMENT_CAPTURE_PUBLISHABLE_KEY", "")),
		allowMockRaw:   get("PAYMENT_CAPTURE_ALLOW_MOCK", ""),
	}
	if p.Provider == "" {
		p.Provider = PaymentProviderMock
	}
	p.AllowMock, _ = strconv.ParseBool(p.allowMockRaw) // Validate refuses a value that is not a boolean
	return p
}

// Mock reports whether the provider is the mock capture.
func (p PaymentCapture) Mock() bool { return p.Provider == PaymentProviderMock }

// validate refuses a payment capture setting that cannot work or that would put the mock in front of
// real customers by accident: the mock is refused with APP_ENV=production (or "prod") unless
// PAYMENT_CAPTURE_ALLOW_MOCK=true, as the mock gateway is (docs/interfaces/external/payment-gateway.md
// section 10). The UI only ever offers what this says.
func (p PaymentCapture) validate(lookup func(string) (string, bool)) error {
	if p.Provider == "" { // a Config that never went through Load: the default
		p.Provider = PaymentProviderMock
	}
	if p.allowMockRaw != "" {
		if _, err := strconv.ParseBool(p.allowMockRaw); err != nil {
			return fmt.Errorf("PAYMENT_CAPTURE_ALLOW_MOCK %q is not a boolean (use true or false)", p.allowMockRaw)
		}
	}
	if !paymentProviderPattern.MatchString(p.Provider) {
		return fmt.Errorf("PAYMENT_CAPTURE_PROVIDER %q must be a short lower-case name such as %q", p.Provider, PaymentProviderMock)
	}
	if p.Mock() {
		if env, _ := lookup("APP_ENV"); isProduction(env) && !p.AllowMock {
			return fmt.Errorf("PAYMENT_CAPTURE_PROVIDER %q is the mock card capture, a test double: refused with APP_ENV=%s "+
				"(configure the payment provider, or set PAYMENT_CAPTURE_ALLOW_MOCK=true to run it knowingly)", p.Provider, strings.TrimSpace(env))
		}
		return nil
	}
	if p.PublishableKey == "" {
		return errors.New("PAYMENT_CAPTURE_PUBLISHABLE_KEY is required for a payment provider other than the mock")
	}
	if !paymentKeyPattern.MatchString(p.PublishableKey) {
		return errors.New("PAYMENT_CAPTURE_PUBLISHABLE_KEY must be one visible token without blanks")
	}
	return nil
}
