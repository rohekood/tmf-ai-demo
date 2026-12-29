package erasure_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
)

func TestNewTombstoneIDIsRandomAndShaped(t *testing.T) {
	a, b := erasure.NewTombstoneID(), erasure.NewTombstoneID()
	assert.NotEqual(t, a, b, "a fresh id every time: never derived from the customer")
	assert.True(t, erasure.IsTombstoneID(a))
	assert.True(t, strings.HasPrefix(a, "erased-"))
	assert.Len(t, a, len("erased-")+36)
}

func TestIsTombstoneID(t *testing.T) {
	for id, want := range map[string]bool{
		"erased-0b0b3b3e-5d5a-4a4a-8a8a-1c1c1c1c1c1c": true,
		"erased-0B0B3B3E-5D5A-4A4A-8A8A-1C1C1C1C1C1C": false, // not the canonical lower case form
		"erased-0b0b3b3e-5d5a-1a4a-8a8a-1c1c1c1c1c1c": false, // a version 1 uuid
		"erased-not-a-uuid":                           false,
		"0b0b3b3e-5d5a-4a4a-8a8a-1c1c1c1c1c1c":        false,
		"":                                            false,
	} {
		assert.Equal(t, want, erasure.IsTombstoneID(id), id)
	}
}

func TestValidateCustomerID(t *testing.T) {
	assert.NoError(t, erasure.ValidateCustomerID("c-1"))
	assert.NoError(t, erasure.ValidateCustomerID(strings.Repeat("x", 255)))
	assert.NoError(t, erasure.ValidateCustomerID(strings.Repeat("é", 255)), "255 characters, not bytes")

	for _, bad := range []string{"", "   ", "\t\n", strings.Repeat("x", 256), strings.Repeat("é", 256)} {
		err := erasure.ValidateCustomerID(bad)
		require.ErrorIs(t, err, erasure.ErrInvalidCustomerID, "%q", bad)
	}
	assert.ErrorContains(t, erasure.ValidateCustomerID(strings.Repeat("x", 256)), "256 characters, at most 255")
	assert.ErrorContains(t, erasure.ValidateCustomerID(" "), "blank")
}
