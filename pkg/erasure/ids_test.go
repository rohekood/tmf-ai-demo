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
// canonical null means both reject: Go returns the input unchanged.
func TestCanonicalCustomerIDSharedVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/customer_id_vectors.json")
	require.NoError(t, err)
	var file struct {
		Vectors []struct {
			Name      string  `json:"name"`
			Input     string  `json:"input"`
			Canonical *string `json:"canonical"`
		} `json:"vectors"`
	}
	require.NoError(t, json.Unmarshal(raw, &file))
	require.NotEmpty(t, file.Vectors)
	for _, v := range file.Vectors {
		want := v.Input // an input that is not accepted comes back as given
		if v.Canonical != nil {
			want = *v.Canonical
		}
		assert.Equal(t, want, erasure.CanonicalCustomerID(v.Input), v.Name)
	}
}

func TestCanonicalCustomerIDRejectsWrappedForms(t *testing.T) {
	const id = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	for _, in := range []string{
		"x" + id + "y", "[" + id + "]", "(" + id + ")", "{" + id + "]", "{" + id, id + "}", "\x00" + id + "\x00",
		"{{" + id + "}}", "urn:uuid:{" + id + "}", "{urn:uuid:" + id + "}", "urn:uuid:aaaaaaaabbbb4ccc8dddeeeeeeeeeeee",
		"{aaaaaaaabbbb4ccc8dddeeeeeeeeeeee}", "urn:uuid:" + id + "x", "urn:uuid:", "\u00e9" + id[:35], "\u212a" + id,
	} {
		assert.Equal(t, in, erasure.CanonicalCustomerID(in), "%q", in)
	}
}

// TestCanonicalCustomerIDDifferentialTable pins the output of CanonicalCustomerID on a generated
// corpus (every accepted form of a few uuids, each with every single-byte wrap, insertion, deletion
// and substitution) to testdata/customer_id_differential.json, which the Auth0 Action's node test
// replays: the Action must accept exactly what Go canonicalises and give the same string, on inputs
// well beyond the hand-written vectors. The corpus is deterministic; regenerate the table with
// UPDATE_DIFFERENTIAL=1 after a deliberate rule change (and expect the node test to follow).
func TestCanonicalCustomerIDDifferentialTable(t *testing.T) {
	type row struct {
		Input     string `json:"input"`
		Canonical string `json:"canonical"`
	}
	var rows []row
	seen := map[string]bool{}
	for _, in := range differentialCorpus() {
		if seen[in] {
			continue
		}
		seen[in] = true
		rows = append(rows, row{in, erasure.CanonicalCustomerID(in)})
	}
	require.Greater(t, len(rows), 2000)
	require.Less(t, len(rows), 4000, "keep the table small")
	accepted := 0
	for _, r := range rows {
		if r.Canonical != r.Input || isLowerHyphenated(r.Input) {
			accepted++
			require.True(t, isLowerHyphenated(r.Canonical), "%q accepted as %q", r.Input, r.Canonical)
		}
	}
	assert.Greater(t, accepted, 100, "the corpus must contain accepted inputs")

	var sb strings.Builder
	sb.WriteString("{\n \"_doc\": \"Generated by TestCanonicalCustomerIDDifferentialTable in pkg/erasure (UPDATE_DIFFERENTIAL=1 regenerates). canonical is pkg/erasure.CanonicalCustomerID(input); an input Go does not accept comes back unchanged, which the Action must reject (no claim).\",\n \"cases\": [\n")
	for i, r := range rows {
		line, err := json.Marshal(r)
		require.NoError(t, err)
		sb.Write(line)
		if i < len(rows)-1 {
			sb.WriteByte(',')
		}
		sb.WriteByte('\n')
	}
	sb.WriteString(" ]\n}\n")
	out := []byte(sb.String())
	const file = "testdata/customer_id_differential.json"
	if os.Getenv("UPDATE_DIFFERENTIAL") != "" {
		require.NoError(t, os.WriteFile(file, out, 0o600))
	}
	have, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.True(t, string(have) == string(out), "%s is stale: run UPDATE_DIFFERENTIAL=1 go test ./pkg/erasure -run Differential", file)
}

func isLowerHyphenated(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case i == 8 || i == 13 || i == 18 || i == 23:
			if c != '-' {
				return false
			}
		case (c < '0' || c > '9') && (c < 'a' || c > 'f'):
			return false
		}
	}
	return true
}
