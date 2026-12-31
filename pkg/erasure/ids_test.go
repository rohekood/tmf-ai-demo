package erasure_test

import (
	"encoding/json"
	"os"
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

func TestCanonicalCustomerID(t *testing.T) {
	const canon = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	for name, in := range map[string]string{
		"canonical": canon, "upper case": "AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE", "mixed": "aaaaAAAA-bbbb-4ccc-8ddd-eeeeeeeeeeee",
		"braced": "{" + canon + "}", "urn": "urn:uuid:" + canon, "unhyphenated": "aaaaaaaabbbb4ccc8dddeeeeeeeeeeee",
	} {
		assert.Equal(t, canon, erasure.CanonicalCustomerID(in), name)
	}
	for _, in := range []string{"customer-1", "Customer-1", "", " " + canon, canon + " ", "AAAAAAAA-BBBB-4CCC-8DDD", "cust_ABC"} {
		assert.Equal(t, in, erasure.CanonicalCustomerID(in), "not a uuid: unchanged: %q", in)
	}
}

// TestCanonicalCustomerIDSharedVectors runs the vectors the Auth0 Action's node test also runs
// (identity/auth0/actions/customer-id-claim.test.js), so the two canonicalisations cannot drift.
func TestCanonicalCustomerIDSharedVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/customer_id_vectors.json")
	require.NoError(t, err)
	var file struct {
		Vectors []struct {
			Name      string  `json:"name"`
			Input     string  `json:"input"`
			Canonical *string `json:"canonical"`
			Go        *string `json:"go"`
		} `json:"vectors"`
	}
	require.NoError(t, json.Unmarshal(raw, &file))
	require.NotEmpty(t, file.Vectors)
	for _, v := range file.Vectors {
		want := v.Input // an input that is not a uuid comes back as given
		switch {
		case v.Go != nil:
			want = *v.Go
		case v.Canonical != nil:
			want = *v.Canonical
		}
		assert.Equal(t, want, erasure.CanonicalCustomerID(v.Input), v.Name)
		if v.Canonical != nil {
			// whatever the Action accepts, Go accepts and canonicalises identically
			assert.Equal(t, *v.Canonical, erasure.CanonicalCustomerID(v.Input), v.Name)
		}
	}
}
