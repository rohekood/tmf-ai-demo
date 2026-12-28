package paymenttoken_test

import (
	"errors"
	"strings"
	"testing"

	"tmf/pkg/paymenttoken"
)

func TestValidate(t *testing.T) {
	tests := []struct {
		name  string
		token string
		want  error
	}{
		{"mock visa token", "tok_mock_visa_4242", nil},
		{"provider style id", "pm_1Abc23XyZ:live-9.v2", nil},
		{"shortest", "abcdefgh", nil},
		{"longest", strings.Repeat("a", paymenttoken.MaxLen), nil},
		{"empty", "", paymenttoken.ErrMissing},
		{"too short", "abcdefg", paymenttoken.ErrMalformed},
		{"too long", strings.Repeat("a", paymenttoken.MaxLen+1), paymenttoken.ErrMalformed},
		{"blank inside", "tok mock visa", paymenttoken.ErrMalformed},
		{"blank around", " tok_mock_visa ", paymenttoken.ErrMalformed},
		{"newline", "tok_mock_visa\n", paymenttoken.ErrMalformed},
		{"non ascii", "tok_mock_visä_1", paymenttoken.ErrMalformed},
		{"quote", `tok_"mock"_visa`, paymenttoken.ErrMalformed},
		{"card number", "4111111111111111", paymenttoken.ErrCardNumber},
		{"card number with dashes", "4111-1111-1111-1111", paymenttoken.ErrCardNumber},
		{"twelve digits", "123456789012", paymenttoken.ErrCardNumber},
		{"nineteen digits", "1234567890123456789", paymenttoken.ErrCardNumber},
		{"eleven digits is an id", "12345678901", nil},
		{"twenty digits is an id", "12345678901234567890", nil},
		{"digits with letters", "4111111111111111x", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := paymenttoken.Validate(tt.token)
			if !errors.Is(err, tt.want) || (tt.want == nil) != (err == nil) {
				t.Fatalf("Validate(%q) = %v, want %v", tt.token, err, tt.want)
			}
		})
	}
}

func TestValidateErrorNeverQuotesTheToken(t *testing.T) {
	for _, tok := range []string{"4111111111111111", "bad token with spaces", strings.Repeat("z", 200)} {
		if err := paymenttoken.Validate(tok); err == nil || strings.Contains(err.Error(), tok) {
			t.Fatalf("Validate(%q) error %v must not quote the token", tok, err)
		}
	}
}

func TestMask(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", ""},
		{"a", "***"},
		{"abc", "***"},
		{"abcdefg", "a***g"},
		{"abcdefgh", "ab***gh"},
		{"tok_mock_visa_4242", "tok_***4242"},
		{strings.Repeat("a", 100), "aaaa***aaaa"},
		{"4111111111111111", "4111***1111"},
	}
	for _, tt := range tests {
		if got := paymenttoken.Mask(tt.in); got != tt.want {
			t.Errorf("Mask(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestMaskNeverRevealsMoreThanAQuarterEachSide(t *testing.T) {
	for n := 1; n <= 120; n++ {
		tok := strings.Repeat("x", n)
		masked := paymenttoken.Mask(tok)
		if strings.Count(masked, "x") > n/2 {
			t.Fatalf("Mask of %d characters reveals %d: %q", n, strings.Count(masked, "x"), masked)
		}
	}
}

func TestLooksLikeCardNumber(t *testing.T) {
	for in, want := range map[string]bool{
		"4111111111111111": true, "4111 1111 1111 1111": false, "4111-1111-1111-1111": true,
		"": false, "12345678901": false, "12345678901234567890": false, "pm_123456789012": false,
	} {
		if got := paymenttoken.LooksLikeCardNumber(in); got != want {
			t.Errorf("LooksLikeCardNumber(%q) = %v, want %v", in, got, want)
		}
	}
}
