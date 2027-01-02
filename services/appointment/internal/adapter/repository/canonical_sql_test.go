package repository_test

import (
	"math/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/appointment/internal/adapter/repository"
	"tmf/services/appointment/internal/core/domain"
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

// The SQL canonical_customer_id (migration 000009), which the trigger applies to every write, agrees
// with domain.CanonicalCustomerID (strings.TrimSpace + erasure.CanonicalCustomerID) on every input.
func TestCanonicalCustomerID_SQLAgreesWithGo(t *testing.T) {
	db := newDB(t)
	for _, in := range canonicalInputs() {
		var got string
		require.NoError(t, db.Raw(`SELECT canonical_customer_id(?)`, in).Scan(&got).Error, "%q", in)
		assert.Equal(t, domain.CanonicalCustomerID(in), got, "input %q", in)
	}
}

// Raw SQL, as a pod of the previous release, a seed script or a person writes it, lands in the
// canonical form (insert, and update of the column) and an erase then leaves nothing.
func TestCanonicalTrigger_RawWritesAreCanonicalAndErasedWholly(t *testing.T) {
	db := newDB(t)
	const upper, lower = "0A1B2C3D-0000-4000-8000-ABCDEF012345", "0a1b2c3d-0000-4000-8000-abcdef012345"
	insert := func(id, customer string, start string) {
		require.NoError(t, db.Exec(`INSERT INTO appointments (id, technician_id, slot_start, slot_end, status, customer_id)
			VALUES (?, 'TECH-001', ?::timestamptz, ?::timestamptz + interval '2 hours', 'confirmed', ?)`, id, start, start, customer).Error)
	}
	insert(newUUIDString(1), upper, "2026-12-29 10:00+00")
	insert(newUUIDString(2), "{"+upper+"}", "2026-12-29 12:00+00")
	insert(newUUIDString(3), "plain-id", "2026-12-30 10:00+00")
	require.NoError(t, db.Exec(`UPDATE appointments SET customer_id = ? WHERE id = ?`, strings.ReplaceAll(upper, "-", ""), newUUIDString(3)).Error)

	assert.EqualValues(t, 3, count(t, db, `SELECT count(*) FROM appointments WHERE customer_id = ?`, lower), "every form of the id is stored canonically")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data ->> 'customer_id' = ? OR new_data ->> 'customer_id' LIKE '{%'`, upper), "the audit trigger sees the canonical id")

	res, err := anonymise(t, db, lower)

	require.NoError(t, err)
	assert.EqualValues(t, 3, res.Appointments)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data::text ILIKE ? OR original_data::text ILIKE ?`, "%"+lower+"%", "%"+lower+"%"))
}

func newUUIDString(n int) string {
	return strings.Repeat("0", 8) + "-0000-4000-8000-00000000000" + string(rune('0'+n))
}

// Migration 000009 on a database that holds rows written by the previous release: ids in other forms
// become canonical in the table and in the audit copies (also user_name when it is a uuid), a staff
// name is left alone, and a database that already holds canonical ids changes nothing.
func TestMigration000009_RewritesIdsOfTheRowsOfThePreviousRelease(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	require.NoError(t, repository.Steps(url, stepsBackTo(t, 8)))
	db := openDB(t, url)
	const upper, lower = "0A1B2C3D-0000-4000-8000-ABCDEF012345", "0a1b2c3d-0000-4000-8000-abcdef012345"
	require.NoError(t, db.Exec(`INSERT INTO technicians (id, name) VALUES ('TECH-001', 'Tech')`).Error)
	tx := func(user string, customer string, id string, start string) {
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			require.NoError(t, tx.Exec(`SELECT set_config('app.current_user', ?, true)`, user).Error)
			return tx.Exec(`INSERT INTO appointments (id, technician_id, slot_start, slot_end, status, customer_id)
				VALUES (?, 'TECH-001', ?::timestamptz, ?::timestamptz + interval '2 hours', 'confirmed', ?)`, id, start, start, customer).Error
		}))
	}
	tx("{"+upper+"}", upper, newUUIDString(1), "2026-12-29 10:00+00")
	tx("Staff.Bob", " "+strings.ReplaceAll(lower, "-", ""), newUUIDString(2), "2026-12-29 12:00+00")
	tx("system.appointment", lower, newUUIDString(3), "2026-12-30 10:00+00")
	require.NoError(t, db.Exec(`UPDATE audit.logged_actions SET user_name = ? WHERE new_data ->> 'id' = ?`, upper, newUUIDString(1)).Error)

	require.NoError(t, repository.Migrate(url))

	assert.EqualValues(t, 3, count(t, db, `SELECT count(*) FROM appointments WHERE customer_id = ?`, lower))
	assert.EqualValues(t, 3, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'appointments' AND new_data ->> 'customer_id' = ?`, lower))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name ILIKE ? AND user_name <> ?`, "%0a1b2c3d%", lower))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, lower), "a uuid actor in another form is rewritten")
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'Staff.Bob'`), "a staff name is left alone")
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'system.appointment'`))
	require.NoError(t, repository.Steps(url, -1), "the down migration drops the functions and the trigger")
	require.NoError(t, repository.Migrate(url))
}
