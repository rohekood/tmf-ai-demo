package config

import (
	"strings"
	"testing"
)

func TestLoad_PaymentCapture(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want PaymentCapture
	}{
		"unset is the mock":    {nil, PaymentCapture{Provider: PaymentProviderMock}},
		"blank is the mock":    {map[string]string{"PAYMENT_CAPTURE_PROVIDER": "  "}, PaymentCapture{Provider: PaymentProviderMock}},
		"named and normalised": {map[string]string{"PAYMENT_CAPTURE_PROVIDER": " Stripe ", "PAYMENT_CAPTURE_PUBLISHABLE_KEY": " pk_live_x "}, PaymentCapture{Provider: "stripe", PublishableKey: "pk_live_x"}},
		"allow mock":           {map[string]string{"PAYMENT_CAPTURE_ALLOW_MOCK": "true"}, PaymentCapture{Provider: PaymentProviderMock, AllowMock: true}},
		"allow mock garbage":   {map[string]string{"PAYMENT_CAPTURE_ALLOW_MOCK": "maybe"}, PaymentCapture{Provider: PaymentProviderMock}},
	} {
		t.Run(name, func(t *testing.T) {
			for _, k := range []string{"PAYMENT_CAPTURE_PROVIDER", "PAYMENT_CAPTURE_PUBLISHABLE_KEY", "PAYMENT_CAPTURE_ALLOW_MOCK"} {
				t.Setenv(k, tc.env[k])
			}
			got := Load().Payment
			got.allowMockRaw = ""
			if got != tc.want {
				t.Errorf("Payment = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The shop must not offer the provider's mock capture in production by accident: same rule as the
// mock gateway of Account Payment (GATEWAY_PROVIDER / GATEWAY_ALLOW_MOCK).
func TestValidate_PaymentCapture(t *testing.T) {
	prod := map[string]string{"APP_ENV": "production"}
	cases := []struct {
		name    string
		p       PaymentCapture
		env     map[string]string
		wantErr string
	}{
		{"mock in development", PaymentCapture{Provider: PaymentProviderMock}, nil, ""},
		{"mock needs no key", PaymentCapture{Provider: PaymentProviderMock}, map[string]string{"APP_ENV": "staging"}, ""},
		{"mock refused in production", PaymentCapture{Provider: PaymentProviderMock}, prod, "refused with APP_ENV=production"},
		{"mock refused with prod padded", PaymentCapture{Provider: PaymentProviderMock}, map[string]string{"APP_ENV": " Prod "}, "refused with APP_ENV"},
		{"mock allowed knowingly", PaymentCapture{Provider: PaymentProviderMock, AllowMock: true, allowMockRaw: "true"}, prod, ""},
		{"allow flag false still refuses", PaymentCapture{Provider: PaymentProviderMock, allowMockRaw: "false"}, prod, "refused"},
		{"allow flag not a boolean", PaymentCapture{Provider: PaymentProviderMock, allowMockRaw: "yes please"}, nil, "PAYMENT_CAPTURE_ALLOW_MOCK"},
		{"real provider with a key in production", PaymentCapture{Provider: "stripe", PublishableKey: "pk_live_x"}, prod, ""},
		{"real provider needs a key", PaymentCapture{Provider: "stripe"}, nil, "PAYMENT_CAPTURE_PUBLISHABLE_KEY"},
		{"provider name is a slug", PaymentCapture{Provider: "Str ipe", PublishableKey: "k"}, nil, "PAYMENT_CAPTURE_PROVIDER"},
		{"provider name is not too long", PaymentCapture{Provider: strings.Repeat("a", 33), PublishableKey: "k"}, nil, "PAYMENT_CAPTURE_PROVIDER"},
		{"key is one visible token", PaymentCapture{Provider: "stripe", PublishableKey: "pk live"}, nil, "PAYMENT_CAPTURE_PUBLISHABLE_KEY"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{AuthIssuerMode: IssuerModeAuth0, Payment: tc.p}
			err := cfg.validate(env(tc.env))
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("error = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}
