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
