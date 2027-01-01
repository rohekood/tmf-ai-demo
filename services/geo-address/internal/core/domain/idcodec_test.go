package domain_test

import (
	"encoding/base64"
	"encoding/json"
	"strings"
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

func TestIDCarriesAVersionByte(t *testing.T) {
	id := codec(t, secret).ID(domain.Address{Street: "Main St", City: "Berlin"})
	raw, err := base64.RawURLEncoding.DecodeString(id)
	require.NoError(t, err)
	assert.Equal(t, byte(domain.IDVersion), raw[0])
}

func TestDecodeRefusesLegacyAndUnknownVersions(t *testing.T) {
	c := codec(t, secret)
	a := domain.Address{Street: "Main St", City: "Berlin"}
	raw, err := json.Marshal(a)
	require.NoError(t, err)

	// control: the same plaintext sealed under the current version is accepted
	got, err := c.Decode(c.SealRaw(raw))
	require.NoError(t, err)
	assert.Equal(t, a, got)

	for name, id := range map[string]string{
		"unprefixed (previous release)": c.SealLegacy(raw),
		"version 0":                     c.SealVersion(0, raw),
		"next version":                  c.SealVersion(domain.IDVersion+1, raw),
		"version 255":                   c.SealVersion(255, raw),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := c.Decode(id)
			assert.ErrorIs(t, err, domain.ErrUnknownAddress)
		})
	}
}

// The version is bound as additional data: relabelling a sealed id with another version byte
// cannot yield an id that authenticates.
func TestVersionByteIsAuthenticated(t *testing.T) {
	c := codec(t, secret)
	id := c.ID(domain.Address{Street: "Main St", City: "Berlin"})
	raw, err := base64.RawURLEncoding.DecodeString(id)
	require.NoError(t, err)
	raw[0] = domain.IDVersion + 1
	_, err = c.Decode(base64.RawURLEncoding.EncodeToString(raw))
	assert.ErrorIs(t, err, domain.ErrUnknownAddress)
}

// worstCase is the valid address whose id is longest: every free-text field at the length limit
// and made of characters that JSON escapes to six bytes ("<"; a control character would too, but
// is no longer a valid address character).
func worstCase() domain.Address {
	long := strings.Repeat("<", 200)
	return domain.Address{Street: long, Number: long, City: long, Zip: "1234567890", Country: long}
}

func TestTheCapNeverRejectsTheLongestValidID(t *testing.T) {
	c := codec(t, secret)
	a := worstCase()
	require.Empty(t, domain.Validate(a), "the worst case must itself be valid")
	id := c.ID(a)
	assert.LessOrEqual(t, len(id), domain.MaxIDLen)
	assert.Greater(t, len(id), domain.MaxIDLen-64, "the cap is only a little above the real maximum")
	got, err := c.Decode(id)
	require.NoError(t, err)
	assert.Equal(t, a, got)
}

// sealedPadded seals a valid address followed by n spaces of JSON whitespace, which still
// parses, so the only thing that can make Decode refuse the id is its length.
func sealedPadded(t *testing.T, c domain.IDCodec, n int) string {
	t.Helper()
	raw, err := json.Marshal(domain.Address{Street: "Main St", City: "Berlin"})
	require.NoError(t, err)
	return c.SealRaw(append(raw, []byte(strings.Repeat(" ", n))...))
}

func TestDecodeCapsTheIDLengthAtTheBoundary(t *testing.T) {
	c := codec(t, secret)
	var atMax, over string
	for n := 0; ; n++ {
		id := sealedPadded(t, c, n)
		if len(id) <= domain.MaxIDLen {
			atMax = id
			continue
		}
		over = id
		break
	}
	assert.Greater(t, len(atMax), domain.MaxIDLen-4, "the longest id within the cap")
	assert.Greater(t, len(over), domain.MaxIDLen)
	_, err := c.Decode(atMax)
	assert.NoError(t, err, "an id at the cap is decoded")
	_, err = c.Decode(over)
	assert.ErrorIs(t, err, domain.ErrUnknownAddress, "the first id over the cap is refused")
}

func TestDecodeRefusesAnOversizedIDWithoutDecoding(t *testing.T) {
	c := codec(t, secret)
	for _, n := range []int{domain.MaxIDLen + 1, 100000} {
		_, err := c.Decode(strings.Repeat("A", n))
		assert.ErrorIs(t, err, domain.ErrUnknownAddress)
	}
}
