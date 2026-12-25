package domain_test

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/geo-address/internal/core/domain"
)

const secret = "0123456789abcdef-test-secret"

func codec(t *testing.T, s string) domain.IDCodec {
	t.Helper()
	c, err := domain.NewIDCodec([]byte(s))
	require.NoError(t, err)
	return c
}

func TestNewIDCodecRefusesAWeakSecret(t *testing.T) {
	_, err := domain.NewIDCodec([]byte("short"))
	assert.ErrorIs(t, err, domain.ErrWeakIDKey)
}

func TestIDRoundTripsAndIsDeterministic(t *testing.T) {
	a := domain.Address{Street: "Main St", Number: "1", City: "Berlin", Zip: "10115"}
	c := codec(t, secret)
	id := c.ID(a)
	assert.Equal(t, id, c.ID(a), "the same address always gets the same id")
	assert.NotEqual(t, id, c.ID(domain.Address{Street: "Main St", Number: "2", City: "Berlin", Zip: "10115"}))
	got, err := c.Decode(id)
	require.NoError(t, err)
	assert.Equal(t, a, got)
}

// The id sits in URLs and access logs: it must not contain the address in the clear, in
// base64 or in any readable form, and must not decode as base64url JSON the way the first
// version of the id did.
func TestIDIsOpaque(t *testing.T) {
	a := domain.Address{Street: "Confidential Allee", Number: "7741", City: "Berlin"}
	id := codec(t, secret).ID(a)
	assert.Regexp(t, `^[A-Za-z0-9_-]+$`, id)
	raw, err := base64.RawURLEncoding.DecodeString(id)
	require.NoError(t, err)
	for _, leak := range []string{"Confidential", "7741", "Berlin", "street", "{"} {
		assert.NotContains(t, id, leak)
		assert.NotContains(t, string(raw), leak)
	}
}

func TestDecodeRefusesIDsThatWereNotIssuedUnderTheSecret(t *testing.T) {
	a := domain.Address{Street: "Main St", City: "Berlin"}
	id := codec(t, secret).ID(a)

	flipped := []byte(id)
	flipped[len(flipped)/2] ^= 1 // still base64url: one bit of the sealed bytes changes
	legacy := base64.RawURLEncoding.EncodeToString([]byte(`{"street":"Main St","city":"Berlin"}`))
	for name, c := range map[string]struct {
		c  domain.IDCodec
		id string
	}{
		"other secret":    {codec(t, "another-secret-of-length"), id},
		"tampered":        {codec(t, secret), string(flipped)},
		"truncated":       {codec(t, secret), id[:10]},
		"empty":           {codec(t, secret), ""},
		"not base64":      {codec(t, secret), "***"},
		"legacy readable": {codec(t, secret), legacy},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := c.c.Decode(c.id)
			assert.ErrorIs(t, err, domain.ErrUnknownAddress)
		})
	}
}

func TestDecodeRefusesAuthenticSealsOfNonAddresses(t *testing.T) {
	c := codec(t, secret)
	for name, raw := range map[string]string{
		"not json":        "nope",
		"not normalized":  `{"street":" Main ","city":"Berlin"}`,
		"invalid address": `{"street":"","city":"Berlin"}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := c.Decode(c.SealRaw([]byte(raw)))
			assert.ErrorIs(t, err, domain.ErrUnknownAddress)
		})
	}
}
