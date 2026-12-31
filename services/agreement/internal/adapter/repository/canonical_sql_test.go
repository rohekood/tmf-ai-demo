package repository_test

import (
	"context"
	"math/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/agreement/internal/adapter/repository"
	"tmf/services/agreement/internal/core/domain"
)

// canonicalInputs is the shared list the Go and the SQL canonical form are compared on: every form
// google/uuid's Parse accepts (including the odd 36+2 byte one, which drops the first byte and
// ignores the last whatever they are), forms it rejects, and the Unicode white space strings.TrimSpace trims.
func canonicalInputs() []string {
	const dashed = "0A1B2C3D-0000-4000-8000-ABCDEF012345"
	hex32 := strings.ReplaceAll(dashed, "-", "")
	in := []string{
		"", " ", "x", "Customer-ABC", "  padded-id  ", dashed, strings.ToLower(dashed), hex32, strings.ToLower(hex32),
		"{" + dashed + "}", "(" + dashed + ")", "x" + dashed + "y", "\x01" + dashed + "\x7f", "é" + dashed, dashed + "é", "éé" + dashed,
		"é" + dashed[:35], dashed[:35] + "é", "{" + dashed, dashed + "}", "{" + dashed + "}}",
		"urn:uuid:" + dashed, "URN:UUID:" + dashed, "Urn:Uuid:" + strings.ToLower(dashed), "urn:uuid:" + hex32, "urn:uuid:" + dashed + " x",
		"urn:uuid{" + dashed, "urn:uuid:", "uuid:" + dashed, "ſurn:uuid:" + dashed[:27], "K" + dashed,
		hex32[:31], hex32 + "0", hex32[:31] + "g", dashed[:35] + "g", strings.Replace(dashed, "-", "_", 1), strings.Replace(dashed, "-", "", 2),
		dashed + dashed, "00000000-0000-0000-0000-000000000000", "ffffffff-ffff-ffff-ffff-ffffffffffff", "FFFFFFFF-FFFF-FFFF-FFFF-FFFFFFFFFFFF",
		"GGGGGGGG-GGGG-GGGG-GGGG-GGGGGGGGGGGG", "{GGGGGGGG-GGGG-GGGG-GGGG-GGGGGGGGGGGG}", "erased-0b0b3b3e-5d5a-4a4a-8a8a-1c1c1c1c1c1c",
		"\u0130" + dashed, dashed + "\u212a", "日本語-customer",
	}
	// strings.TrimSpace's set, on both ends, around a uuid and a non-uuid.
	spaces := []string{" ", "\t", "\n", "\v", "\f", "\r", "\u0085", "\u00a0", "\u1680", "\u2000", "\u2001", "\u2002", "\u2003", "\u2004",
		"\u2005", "\u2006", "\u2007", "\u2008", "\u2009", "\u200a", "\u2028", "\u2029", "\u202f", "\u205f", "\u3000",
		// neighbours that are not white space and must stay
		"\u200b", "\u2060", "\ufeff", "\u180e", "\u0084", "\u00a1", "\u1681", "\u200c", "\u202e", "\u3001", "\u2010",
	}
	for _, sp := range spaces {
		in = append(in, sp+dashed+sp, sp+"c-1"+sp, sp+"{"+dashed+"}", "{"+dashed+"}"+sp, sp, sp+sp+hex32, "x"+sp+dashed)
	}
	// A deterministic walk of single-character mutations of each uuid form.
	rnd := rand.New(rand.NewSource(7)) //nolint:gosec // a reproducible test corpus, not security
	alphabet := []rune("0123456789abcdefABCDEFgG-{}:u \tx\u00e9\u2003")
	bases := []string{dashed, hex32, "{" + dashed + "}", "urn:uuid:" + dashed, "x" + dashed + "y"}
	for i := 0; i < 400; i++ {
		r := []rune(bases[i%len(bases)])
		switch rnd.Intn(3) {
		case 0:
			r[rnd.Intn(len(r))] = alphabet[rnd.Intn(len(alphabet))]
		case 1:
			j := rnd.Intn(len(r))
			r = append(r[:j], r[j+1:]...)
		default:
			j := rnd.Intn(len(r) + 1)
			r = append(r[:j], append([]rune{alphabet[rnd.Intn(len(alphabet))]}, r[j:]...)...)
		}
		in = append(in, string(r))
	}
	return in
}

// The SQL canonical_customer_id (migration 000006), which the trigger applies to every write, agrees
// with domain.CanonicalCustomerID (strings.TrimSpace + uuid.Parse) on every input.
func TestCanonicalCustomerID_SQLAgreesWithGo(t *testing.T) {
	db := migrated(t, "agreement_canon_sql_go")
	for _, in := range canonicalInputs() {
		var got string
		require.NoError(t, db.Raw(`SELECT canonical_customer_id(?)`, in).Scan(&got).Error, "%q", in)
		assert.Equal(t, domain.CanonicalCustomerID(in), got, "input %q", in)
	}
}

// Raw SQL, as a pod of the previous release, a seed script or a person writes it, lands in the
// canonical form (insert, and update of the column) and an erase then leaves nothing.
func TestCanonicalTrigger_RawWritesAreCanonicalAndErasedWholly(t *testing.T) {
	db := migrated(t, "agreement_canon_trigger")
	const upper, lower = "0A1B2C3D-0000-4000-8000-ABCDEF012345", "0a1b2c3d-0000-4000-8000-abcdef012345"
	insert := func(customer string) string {
		id := newUUID()
		name := "Agreement of " + customer + " Jane Doe"
		if c := strings.TrimSpace(customer); c == "Customer-ABC" || c == "tmp" {
			name = "plain" // a row not yet (or never) the customer's: its audit copy is not redacted
		}
		require.NoError(t, db.Exec(`INSERT INTO agreements (id, order_id, customer_id, name, agreement_type, valid_from, valid_until)
			VALUES (?, ?, ?, ?, 'customer', now(), now())`, id, newUUID(), customer, name).Error)
		return id
	}
	insert(upper)
	insert("{" + upper + "}")
	moved := insert("tmp")
	require.NoError(t, db.Exec(`UPDATE agreements SET customer_id = ? WHERE id = ?`, "URN:UUID:"+upper, moved).Error)
	other := insert("  Customer-ABC  ")

	assert.EqualValues(t, 3, count(t, db, `SELECT count(*) FROM agreements WHERE customer_id = ?`, lower))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM agreements WHERE id = ? AND customer_id = 'Customer-ABC'`, other), "a non-uuid id is only trimmed")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data ->> 'customer_id' = ? OR original_data ->> 'customer_id' = ?`, upper, upper),
		"the audit copy holds the canonical id")

	res, err := repository.NewErasureStore(db, testKeys).EraseCustomer(context.Background(), lower)
	require.NoError(t, err)
	assert.EqualValues(t, 3, res.Agreements)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM agreements WHERE lower(customer_id) = ?`, lower))
	assert.Zero(t, auditMentionsFold(t, db, lower))
	assert.Zero(t, auditMentionsFold(t, db, "Jane Doe"))
}

// Migration 000008: a value wrapped in two arbitrary bytes is not a uuid, in SQL as in Go and in the
// Auth0 Action (google/uuid's Parse would take it), and a braced one still is.
func TestCanonicalCustomerID_SQLRejectsWrappedForms(t *testing.T) {
	db := migrated(t, "agreement_canon_sql_strict")
	const id = "0a1b2c3d-0000-4000-8000-abcdef012345"
	for _, in := range []string{"x" + id + "y", "[" + id + "]", "(" + id + ")", "{" + id + "]", "{" + id, "\x01" + id + "\x7f"} {
		var got string
		require.NoError(t, db.Raw(`SELECT canonical_customer_id(?)`, in).Scan(&got).Error, "%q", in)
		assert.Equal(t, in, got, "%q", in)
		assert.Equal(t, in, domain.CanonicalCustomerID(in), "%q", in)
	}
	var got string
	require.NoError(t, db.Raw(`SELECT canonical_customer_id(?)`, "{"+strings.ToUpper(id)+"}").Scan(&got).Error)
	assert.Equal(t, id, got)
}
