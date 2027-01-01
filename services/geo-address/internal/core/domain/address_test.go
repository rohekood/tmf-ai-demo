package domain_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/services/geo-address/internal/core/domain"
)

func TestNormalizeTrimsEveryField(t *testing.T) {
	got := domain.Address{Street: " Main St ", Number: " 1 ", City: " Berlin", Zip: "10115 ", Country: " DE "}.Normalize()
	assert.Equal(t, domain.Address{Street: "Main St", Number: "1", City: "Berlin", Zip: "10115", Country: "DE"}, got)
}

func TestValidate(t *testing.T) {
	long := strings.Repeat("x", 201)
	for name, tc := range map[string]struct {
		in   domain.Address
		want []domain.Failure
	}{
		"minimal":      {in: domain.Address{Street: "Main St", City: "Berlin"}},
		"full":         {in: domain.Address{Street: "Main St", Number: "1", City: "Berlin", Zip: "10115", Country: "DE"}},
		"uk postcode":  {in: domain.Address{Street: "S", City: "London", Zip: "SW1A 1AA"}},
		"no street":    {in: domain.Address{City: "Berlin"}, want: []domain.Failure{{Field: "street", Reason: "is required"}}},
		"no city":      {in: domain.Address{Street: "Main"}, want: []domain.Failure{{Field: "city", Reason: "is required"}}},
		"bad zip":      {in: domain.Address{Street: "S", City: "C", Zip: "!!"}, want: []domain.Failure{{Field: "zip", Reason: "is not a valid postal code"}}},
		"too long":     {in: domain.Address{Street: long, City: "C", Number: long, Country: long}, want: []domain.Failure{{Field: "street", Reason: "is too long"}, {Field: "number", Reason: "is too long"}, {Field: "country", Reason: "is too long"}}},
		"all required": {in: domain.Address{}, want: []domain.Failure{{Field: "street", Reason: "is required"}, {Field: "city", Reason: "is required"}}},
	} {
		t.Run(name, func(t *testing.T) { assert.Equal(t, tc.want, domain.Validate(tc.in)) })
	}
}

func TestHasControl(t *testing.T) {
	for s, want := range map[string]bool{
		"": false, "Main St": false, "Große Straße": false, "日本語": false, "a-b, c.d": false,
		"a\x00b": true, "a\nb": true, "a\tb": true, "\x7f": true, "\u0085": true, "\x1b[0m": true,
	} {
		assert.Equal(t, want, domain.HasControl(s), "%q", s)
	}
}

// The geography query (RabbitMQ) has no 400: an address with a control character is invalid.
func TestValidateFlagsControlCharacters(t *testing.T) {
	got := domain.Validate(domain.Address{Street: "Main\x00", City: "Ber\nlin", Number: "1\t", Country: "D\x7fE", Zip: "10115"})
	assert.Equal(t, []domain.Failure{
		{Field: "street", Reason: "contains a control character"},
		{Field: "city", Reason: "contains a control character"},
		{Field: "number", Reason: "contains a control character"},
		{Field: "country", Reason: "contains a control character"},
	}, got)
}

func TestErasedNone(t *testing.T) {
	assert.True(t, domain.Erased{}.None())
	assert.False(t, domain.Erased{Addresses: 1}.None())
	assert.False(t, domain.Erased{Validations: 1}.None())
	assert.False(t, domain.Erased{Checks: 1}.None())
}
