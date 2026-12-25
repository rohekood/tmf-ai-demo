package domain_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/services/geo-address/internal/core/domain"
)

func TestNewAddressIDIsARandomCanonicalUUID(t *testing.T) {
	a, b := domain.NewAddressID(), domain.NewAddressID()
	assert.NotEqual(t, a, b)
	assert.True(t, domain.IsAddressID(a))
	assert.Len(t, a, 36)
}

func TestIsAddressID(t *testing.T) {
	const ok = "3f2b8c1e-5a47-4d0e-9c1b-2a6f7e8d9c0b"
	assert.True(t, domain.IsAddressID(ok))
	for name, s := range map[string]string{
		"empty":       "",
		"upper case":  strings.ToUpper(ok),
		"no hyphens":  strings.ReplaceAll(ok, "-", ""),
		"braces":      "{" + ok + "}",
		"urn":         "urn:uuid:" + ok,
		"not hex":     "zzzzzzzz-5a47-4d0e-9c1b-2a6f7e8d9c0b",
		"a legacy id": "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	} {
		assert.False(t, domain.IsAddressID(s), name)
	}
}

func TestAddressKey(t *testing.T) {
	a := domain.Address{Street: "Main St", Number: "1", City: "Berlin", Zip: "10115", Country: "DE"}
	assert.Equal(t, a.Key(), domain.Address{Street: "Main St", Number: "1", City: "Berlin", Zip: "10115", Country: "DE"}.Key())
	assert.Len(t, a.Key(), 64)
	assert.NotContains(t, a.Key(), "Main")

	// Every field counts, and a character moved across a field boundary changes the key.
	seen := map[string]bool{a.Key(): true}
	for _, other := range []domain.Address{
		{Street: "Main St", Number: "2", City: "Berlin", Zip: "10115", Country: "DE"},
		{Street: "main st", Number: "1", City: "Berlin", Zip: "10115", Country: "DE"},
		{Street: "Main St", Number: "1", City: "Berlin", Zip: "10116", Country: "DE"},
		{Street: "Main St", Number: "1", City: "Berlin", Zip: "10115", Country: "AT"},
		{Street: "Main St", Number: "1", City: "Bonn", Zip: "10115", Country: "DE"},
		{Street: "Main St1", Number: "", City: "Berlin", Zip: "10115", Country: "DE"},
		{Street: "Main St", Number: "1B", City: "erlin", Zip: "10115", Country: "DE"},
	} {
		assert.False(t, seen[other.Key()], "%+v collides", other)
		seen[other.Key()] = true
	}
}
