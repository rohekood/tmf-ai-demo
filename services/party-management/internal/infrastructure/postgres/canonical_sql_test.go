package postgres

import (
	"context"
	"encoding/json"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/services/party-management/internal/domain"
	"tmf/services/party-management/internal/partyid"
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
		"\u0130" + dashed, dashed + "\u212a", "日本語-party",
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

// The Go canonical form is the kit's (the form of the ledger ref and of the confirmation) with the
// trim the service adds.
func TestCanonical_IsTheKitsFormAfterATrim(t *testing.T) {
	for _, in := range canonicalInputs() {
		assert.Equal(t, erasure.CanonicalCustomerID(strings.TrimSpace(in)), partyid.Canonical(in), "%q", in)
	}
}

// The SQL canonical_party_id (migration 000018), which the trigger applies to every write, agrees
// with partyid.Canonical (strings.TrimSpace + uuid.Parse) on every input.
func TestCanonicalPartyID_SQLAgreesWithGo(t *testing.T) {
	db, _ := setupTestDB(t)
	for _, in := range canonicalInputs() {
		var got string
		require.NoError(t, db.Raw(`SELECT canonical_party_id(?)`, in).Scan(&got).Error, "%q", in)
		assert.Equal(t, partyid.Canonical(in), got, "input %q", in)
	}
}

// Raw SQL, as a pod of the previous release, a seed script or a person writes it, lands in the
// canonical form (insert, and update of the column), a child row of another form cannot be inserted
// (it fails the foreign key against the canonical parent), and an erase then leaves nothing.
func TestCanonicalTriggers_RawWritesAreCanonicalAndErasedWholly(t *testing.T) {
	db, _ := setupTestDB(t)
	const upper, lower = "0A1B2C3D-0000-4000-8000-ABCDEF012345", "0a1b2c3d-0000-4000-8000-abcdef012345"
	require.NoError(t, db.Exec(`INSERT INTO parties (id, type, status) VALUES (?, 'Individual', 'Active')`, "{"+upper+"}").Error)
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM parties WHERE id = ?`, lower))
	require.NoError(t, db.Exec(`INSERT INTO individuals (id, given_name) VALUES (?, 'Zorqon')`, lower).Error)

	// A child of another form of the id is refused: the parent is canonical.
	err := db.Exec(`INSERT INTO party_characteristics (id, party_id, name, value) VALUES (?, ?, 'n', 'Zorqon')`, uuid.NewString(), upper).Error
	require.Error(t, err)
	require.NoError(t, db.Exec(`INSERT INTO party_characteristics (id, party_id, name, value) VALUES (?, ?, 'n', 'Zorqon')`, uuid.NewString(), lower).Error)

	// UPDATE OF id fires the trigger too.
	moved := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO parties (id, type, status) VALUES (?, 'Organization', 'Active')`, moved).Error)
	require.NoError(t, db.Exec(`UPDATE parties SET id = ? WHERE id = ?`, "URN:UUID:"+strings.ToUpper(moved), moved).Error)
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM parties WHERE id = ?`, moved))

	// The reference to another party is canonical on insert and on update.
	rel := func(related string) string {
		rid := uuid.NewString()
		require.NoError(t, db.Exec(`INSERT INTO related_parties (id, party_id, related_party_id, related_party_name) VALUES (?, ?, ?, 'Zorqon')`, rid, lower, related).Error)
		return rid
	}
	rel("  " + upper + " ")
	other := rel("tmp")
	require.NoError(t, db.Exec(`UPDATE related_parties SET related_party_id = ? WHERE id = ?`, "{"+upper+"}", other).Error)
	assert.EqualValues(t, 2, countOf(t, db, `SELECT count(*) FROM related_parties WHERE related_party_id = ?`, lower))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data ->> 'id' = ? OR original_data ->> 'id' = ?`, upper, upper),
		"the audit copy holds the canonical id")

	_, err = NewPartyRepository(db, testKeys, testOutboxRetention).ErasePerson(context.Background(), upper, allStatuses...)

	require.NoError(t, err)
	assert.Empty(t, mentions(t, db, "zorqon"))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM related_parties WHERE lower(related_party_id) = ?`, lower), "the references of other rows too")
}

// The trigger functions pin their search_path without naming a schema, and nothing in them is
// hard-coded to public (credit-check's review found that a deployment in another schema broke).
func TestCanonicalFunctions_PinTheirSearchPath(t *testing.T) {
	db, _ := setupTestDB(t)
	type fn struct {
		Name   string
		Config string
		Body   string
	}
	var fns []fn
	require.NoError(t, db.Raw(`SELECT proname AS name, COALESCE(array_to_string(proconfig, ','), '') AS config, prosrc AS body
		FROM pg_proc WHERE proname IN ('canonical_party_id', 'canonicalise_party_id', 'canonicalise_related_party_id') ORDER BY proname`).Scan(&fns).Error)
	require.Len(t, fns, 3)
	for _, f := range fns {
		assert.Contains(t, f.Config, "search_path=", "%s pins its search_path", f.Name)
		assert.NotContains(t, f.Body, "public.", "%s hard-codes no schema", f.Name)
	}
	assert.Equal(t, "search_path=pg_catalog, pg_temp", fns[0].Config, "the pure function sees pg_catalog only")
}

func readMigration(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("migrations", name))
	require.NoError(t, err)
	return string(b)
}

// auditRedactConfigV19 is the whitelist migration 000019 rendered: the three tables audited then.
func auditRedactConfigV19() erasure.AuditRedactConfig {
	return erasure.AuditRedactConfig{
		AppRole: "CURRENT_USER", PseudonymiseActor: true,
		Tables: []erasure.AuditTable{
			{Name: "parties", IDKeys: []string{"id"}, Keep: []string{"type", "status", "created_at", "updated_at"}},
			{Name: "individuals", IDKeys: []string{"id"}},
			{Name: "organizations", IDKeys: []string{"id"}, Keep: []string{"is_legal_entity", "organization_type"}},
		},
	}
}

// auditRedactConfig is what this service decides about the audit redaction: what a redacted row of
// each audited table keeps (migration 000021). Names, birth dates, genders, the href (which holds the
// id), contact values and addresses, identification numbers, characteristic names and values, related
// party names and permissions, tax certificate numbers, attachment names and references are dropped.
func auditRedactConfig() erasure.AuditRedactConfig {
	cfg := auditRedactConfigV19()
	stamps := []string{"id", "created_at", "updated_at"}
	withStamps := func(keys ...string) []string { return append(append([]string{}, stamps...), keys...) }
	cfg.Tables = append(cfg.Tables,
		erasure.AuditTable{Name: "party_contact_mediums", IDKeys: []string{"party_id"}, Keep: withStamps("medium_type", "preferred", "valid_for_start", "valid_for_end")},
		erasure.AuditTable{Name: "identifications", IDKeys: []string{"party_id"}, Keep: withStamps("identification_type", "issuing_date", "valid_for_start", "valid_for_end")},
		erasure.AuditTable{Name: "related_parties", IDKeys: []string{"party_id", "related_party_id"}, Keep: withStamps("role", "valid_for_start", "valid_for_end")},
		erasure.AuditTable{Name: "party_characteristics", IDKeys: []string{"party_id"}, Keep: withStamps("value_type")},
		erasure.AuditTable{Name: "external_references", IDKeys: []string{"party_id"}, Keep: withStamps("external_system_id")},
		erasure.AuditTable{Name: "party_tax_exemptions", IDKeys: []string{"party_id"}, Keep: withStamps("valid_for_start", "valid_for_end")},
		erasure.AuditTable{Name: "party_attachments", IDKeys: []string{"owner_id"}, Keep: withStamps("mime_type", "attachment_type", "ref_type")},
	)
	return cfg
}

// The committed migrations are the kit's rendering of its templates, so every service has the same
// SQL; a hand edit or a changed template shows here.
func TestMigrationsAreTheKitsTemplates(t *testing.T) {
	up, down := erasure.LedgerMigration()
	assert.Equal(t, up, readMigration(t, "000017_erased_customers.up.sql"))
	lossy := readMigration(t, "000017_erased_customers.down.sql")
	assert.True(t, strings.HasPrefix(lossy, "-- LOSSY:"), "a down file that drops data says so (MIGRATIONS.md s.4)")
	assert.Equal(t, down, lossy[strings.Index(lossy, "\n")+1:])
	auditUp, auditDown, err := erasure.AuditRedactMigration(auditRedactConfigV19())
	require.NoError(t, err)
	assert.Equal(t, auditUp, readMigration(t, "000019_audit_redact_subject.up.sql"))
	assert.Equal(t, auditDown, readMigration(t, "000019_audit_redact_subject.down.sql"))
	assert.Contains(t, auditUp, "PseudonymiseActor is on", "a person's own writes carry the person's id as the actor")

	// 000021 audits the child tables: the same template with the longer whitelist, and its down
	// restores the body 000019 created.
	up21, _, err := erasure.AuditRedactMigration(auditRedactConfig())
	require.NoError(t, err)
	m21 := readMigration(t, "000021_audit_child_tables.up.sql")
	assert.Contains(t, m21, up21, "000021 holds the kit's rendering of the whitelist")
	down21 := readMigration(t, "000021_audit_child_tables.down.sql")
	assert.True(t, strings.HasSuffix(down21, auditUp), "000021 down restores the 000019 body")
}

// The whitelist keeps every column except the personal ones: a column added later must be decided
// here, not leak into a redacted audit row by default.
func TestAuditWhitelistCoversTheNonPersonalColumns(t *testing.T) {
	db, _ := setupTestDB(t)
	up := readMigration(t, "000021_audit_child_tables.up.sql")
	start := strings.Index(up, "$cfg$") + len("$cfg$")
	end := strings.Index(up[start:], "$cfg$") + start
	var cfg map[string]struct {
		Keep []string `json:"keep"`
	}
	require.NoError(t, json.Unmarshal([]byte(up[start:end]), &cfg))
	personal := map[string]map[string]bool{
		"parties":       {"href": true},
		"individuals":   {"given_name": true, "family_name": true, "middle_name": true, "birth_date": true, "gender": true},
		"organizations": {"trading_name": true},
		"party_contact_mediums": {"value": true, "street1": true, "street2": true, "city": true, "state_or_province": true,
			"postcode": true, "country": true},
		"identifications":       {"identification_id": true, "issuing_authority": true},
		"related_parties":       {"related_party_name": true, "permissions": true},
		"party_characteristics": {"name": true, "value": true},
		"external_references":   {"external_reference_id": true},
		"party_tax_exemptions":  {"certificate_number": true, "issuing_jurisdiction": true},
		"party_attachments":     {"name": true, "ref_id": true},
	}
	idKeys := map[string]map[string]bool{
		"parties": {"id": true}, "individuals": {"id": true}, "organizations": {"id": true},
		"related_parties": {"party_id": true, "related_party_id": true}, "party_attachments": {"owner_id": true},
	}
	for table, dropped := range personal {
		var cols []string
		require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = ? AND table_schema = 'public' ORDER BY ordinal_position`, table).Scan(&cols).Error)
		kept := map[string]bool{}
		for _, k := range cfg[table].Keep {
			kept[k] = true
		}
		for _, c := range cols {
			if idKeys[table][c] || (c == "party_id" && idKeys[table] == nil) { // the subject's id key: the tombstone
				continue
			}
			assert.Equal(t, !dropped[c], kept[c], "%s.%s: kept in a redacted audit row must be decided", table, c)
		}
	}
	for table := range personal {
		var audited int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger' AND tgrelid = ?::regclass AND tgenabled = 'O'`, table).Scan(&audited).Error)
		assert.EqualValues(t, 1, audited, table)
	}
}

// What an erased person's audit rows keep: the whitelist and the tombstone, nothing else.
func TestErasePerson_AuditRowsKeepOnlyTheWhitelist(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ind := person(uuid.NewString(), "keysonly")
	require.NoError(t, repo.CreateIndividual(asUser("staff.bob"), ind))
	ind.FamilyName = "Changedkeysonly"
	require.NoError(t, repo.UpdateIndividual(asUser("staff.bob"), ind))
	_, err := repo.ErasePerson(context.Background(), ind.ID, allStatuses...)
	require.NoError(t, err)

	stamps := []string{"id", "created_at", "updated_at", "redacted"}
	allowed := map[string][]string{
		"parties":               {"id", "type", "status", "created_at", "updated_at", "redacted"},
		"individuals":           {"id", "redacted"},
		"organizations":         {"id", "is_legal_entity", "organization_type", "redacted"},
		"party_contact_mediums": append([]string{"party_id", "medium_type", "preferred", "valid_for_start", "valid_for_end"}, stamps...),
		"identifications":       append([]string{"party_id", "identification_type", "issuing_date", "valid_for_start", "valid_for_end"}, stamps...),
		"related_parties":       append([]string{"party_id", "related_party_id", "role", "valid_for_start", "valid_for_end"}, stamps...),
		"party_characteristics": append([]string{"party_id", "value_type"}, stamps...),
		"external_references":   append([]string{"party_id", "external_system_id"}, stamps...),
		"party_tax_exemptions":  append([]string{"party_id", "valid_for_start", "valid_for_end"}, stamps...),
		"party_attachments":     append([]string{"owner_id", "mime_type", "attachment_type", "ref_type"}, stamps...),
	}
	for table, keys := range allowed {
		var found []string
		require.NoError(t, db.Raw(`SELECT DISTINCT k FROM audit.logged_actions a, LATERAL (
				SELECT jsonb_object_keys(d) AS k FROM unnest(ARRAY[a.original_data, a.new_data]) AS d WHERE d IS NOT NULL) x
			WHERE a.table_name = ?`, table).Scan(&found).Error)
		assert.Subset(t, keys, found, table)
		if table != "organizations" {
			assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = ?`, table), "%s is audited", table)
		}
	}
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'attachment_contents'`), "the attachment bytes are never copied into the audit table")
	for _, marker := range []string{"keysonly", ind.ID} {
		var hits []string
		require.NoError(t, db.Raw(`SELECT DISTINCT table_name FROM audit.logged_actions x WHERE to_jsonb(x)::text ILIKE ?`, "%"+marker+"%").Scan(&hits).Error)
		assert.Empty(t, hits, "no audit copy names %q", marker)
	}
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'individuals'`))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE query IS NOT NULL AND (original_data ->> 'id' LIKE 'erased-%' OR new_data ->> 'id' LIKE 'erased-%')`))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name IN ('parties','individuals') AND (original_data ->> 'id' = ? OR new_data ->> 'id' = ?)`, ind.ID, ind.ID))
}

// Migrations 000017, 000019, 000020, 000021 and 000022 walk down and up again.
func TestMigrations17And19RoundTrip(t *testing.T) {
	db, m := newMigrationDB(t)
	require.NoError(t, m.Up())
	has := func(q string) bool { return countOf(t, db, q) == 1 }

	tableThere := func() bool {
		return countOf(t, db, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'attachment_deletions'`) == 1
	}
	require.True(t, tableThere())
	require.NoError(t, m.Steps(-1)) // 22: the queue of external attachment objects goes
	assert.False(t, tableThere())
	require.NoError(t, m.Steps(1))
	assert.True(t, tableThere())
	require.NoError(t, m.Migrate(21))
	require.NoError(t, m.Steps(-1)) // 21: the child tables leave the audit
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger' AND tgrelid = 'party_contact_mediums'::regclass`))
	assert.EqualValues(t, 3, countOf(t, db, `SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger' AND tgrelid IN ('parties'::regclass, 'individuals'::regclass, 'organizations'::regclass)`))
	require.NoError(t, m.Steps(1))
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger' AND tgrelid = 'party_contact_mediums'::regclass`))
	require.NoError(t, m.Steps(-1))
	require.NoError(t, m.Steps(-1)) // 20: the stricter canonical function, back to the previous one
	assert.True(t, has(`SELECT count(*) FROM pg_proc WHERE proname = 'canonical_party_id'`))
	require.NoError(t, m.Steps(-1)) // 19
	assert.False(t, has(`SELECT count(*) FROM pg_proc WHERE proname = 'redact_subject'`))
	require.NoError(t, m.Steps(-1)) // 18
	assert.False(t, has(`SELECT count(*) FROM pg_proc WHERE proname = 'canonical_party_id'`))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM pg_trigger WHERE tgname IN ('a_canonical_party_id', 'a_canonical_related_party_id')`))
	require.NoError(t, m.Steps(-1)) // 17
	assert.False(t, has(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`))
	require.NoError(t, m.Up())
	assert.True(t, has(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'erased_customers'`))
	assert.True(t, has(`SELECT count(*) FROM pg_proc WHERE proname = 'redact_subject'`))
	assert.EqualValues(t, 2, countOf(t, db, `SELECT count(*) FROM pg_trigger WHERE tgname IN ('a_canonical_party_id', 'a_canonical_related_party_id')`))
}

// Migration 000018 on a database that holds rows written by the previous release: ids in other forms
// become canonical in every table, the references, the outbox payloads and the audit copies; a staff
// name is left; another table's audit rows are not touched; the trigger keeps the next write
// canonical. A database already canonical changes nothing.
func TestMigration000018_RewritesExistingRowsAndCopies(t *testing.T) {
	db, m := newMigrationDB(t)
	require.NoError(t, m.Migrate(17))
	const upper, lower = "0A1B2C3D-0000-4000-8000-ABCDEF012345", "0a1b2c3d-0000-4000-8000-abcdef012345"
	braced := "{" + upper + "}"
	otherLower := uuid.NewString()
	exec := func(q string, args ...any) { require.NoError(t, db.Exec(q, args...).Error) }

	exec(`INSERT INTO parties (id, type, href, status) VALUES (?, 'Individual', ?, 'Active')`, braced, "/party/"+braced)
	exec(`INSERT INTO individuals (id, given_name, family_name, middle_name, birth_date, gender) VALUES (?, 'Zorqon', 'Fam', 'Mid', '1980-01-01', 'F')`, braced)
	exec(`INSERT INTO party_contact_mediums (id, party_id, medium_type, value) VALUES ('cm1', ?, 'email', 'z@example.com')`, braced)
	exec(`INSERT INTO identifications (id, party_id, identification_type, identification_id) VALUES ('id1', ?, 'passport', 'P1')`, braced)
	exec(`INSERT INTO related_parties (id, party_id, related_party_id, related_party_name) VALUES ('rp1', ?, ?, 'Other')`, braced, "urn:uuid:"+otherLower)
	exec(`INSERT INTO party_characteristics (id, party_id, name, value) VALUES ('pc1', ?, 'n', 'v')`, braced)
	exec(`INSERT INTO external_references (id, party_id, external_system_id, external_reference_id) VALUES (?, ?, 'crm', 'x')`, uuid.NewString(), braced)
	exec(`INSERT INTO party_tax_exemptions (id, party_id, certificate_number) VALUES (?, ?, 'T1')`, uuid.NewString(), braced)
	attID := uuid.NewString()
	exec(`INSERT INTO attachment_contents (id, data, party_id) VALUES (?, 'bytes', ?)`, attID, braced)
	exec(`INSERT INTO party_attachments (id, owner_id, name, mime_type, ref_type, ref_id) VALUES (?, ?, 'a', 'text/plain', 'Internal', ?)`, attID, braced, attID)
	exec(`INSERT INTO parties (id, type, status) VALUES (?, 'Organization', 'Active')`, strings.ToUpper(otherLower))
	exec(`INSERT INTO organizations (id, trading_name, is_legal_entity) VALUES (?, 'Org', true)`, strings.ToUpper(otherLower))
	exec(`INSERT INTO parties (id, type, status) VALUES ('plain-id', 'Organization', 'Active')`)
	exec(`INSERT INTO outbox_events (id, routing_key, payload, status) VALUES (?, 'evt.party.updated', ?::jsonb, 'PENDING')`, uuid.NewString(),
		`{"id":"`+braced+`","relatedParties":[{"relatedPartyId":"`+upper+`"},{"relatedPartyId":"plain-id"},{"note":1}]}`)
	exec(`INSERT INTO outbox_events (id, routing_key, payload, status) VALUES (?, 'evt.party.updated', '{"id":7,"relatedParties":"none"}', 'PENDING')`, uuid.NewString())
	exec(`UPDATE audit.logged_actions SET user_name = ?`, upper)
	exec(`INSERT INTO audit.logged_actions (table_name, schema_name, user_name, action, original_data, new_data)
		VALUES ('parties', 'public', 'Staff.Bob', 'U', ?::jsonb, ?::jsonb)`, `{"id":"`+braced+`"}`, `{"id":"`+braced+`"}`)
	exec(`INSERT INTO audit.logged_actions (table_name, schema_name, user_name, action, new_data)
		VALUES ('other', 'public', ?, 'I', ?::jsonb)`, upper, `{"id":"`+upper+`"}`)

	require.NoError(t, m.Migrate(18))

	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM parties WHERE id = ?`, lower))
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM parties WHERE id = ?`, otherLower))
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM parties WHERE id = 'plain-id'`))
	assert.EqualValues(t, 3, countOf(t, db, `SELECT count(*) FROM parties`), "no copy of the old row is left")
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM individuals WHERE id = ? AND given_name = 'Zorqon' AND birth_date = '1980-01-01'`, lower), "the individual kept its data")
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM organizations WHERE id = ?`, otherLower))
	for table, col := range map[string]string{
		"party_contact_mediums": "party_id", "identifications": "party_id", "related_parties": "party_id", "party_characteristics": "party_id",
		"external_references": "party_id", "party_tax_exemptions": "party_id", "party_attachments": "owner_id", "attachment_contents": "party_id",
	} {
		assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM `+table+` WHERE `+col+` = ?`, lower), table)
	}
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM related_parties WHERE related_party_id = ?`, otherLower), "the reference is canonical")
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM outbox_events WHERE payload ->> 'id' = ? AND payload -> 'relatedParties' -> 0 ->> 'relatedPartyId' = ?
		AND payload -> 'relatedParties' -> 1 ->> 'relatedPartyId' = 'plain-id' AND payload -> 'relatedParties' -> 2 ->> 'note' = '1'`, lower, lower), "ids in the payloads, in order")
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM outbox_events WHERE payload ->> 'id' = '7'`), "a payload with no string id is left")
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'parties' AND user_name = 'Staff.Bob' AND original_data ->> 'id' = ? AND new_data ->> 'id' = ?`, lower, lower))
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'parties' AND user_name = ?`, lower), "the uuid actor is canonical")
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'other' AND user_name = ? AND new_data ->> 'id' = ?`, upper, upper),
		"another table's audit rows are not touched")
	assert.EqualValues(t, 3, countOf(t, db, `SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger' AND tgenabled = 'O' AND tgrelid IN ('parties'::regclass, 'individuals'::regclass, 'organizations'::regclass)`), "the audit triggers are back on")

	exec(`UPDATE parties SET id = ? WHERE id = ?`, upper, lower)
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM parties WHERE id = ?`, lower), "the trigger keeps the next write canonical")

	require.NoError(t, m.Steps(-1), "000018 down")
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM pg_proc WHERE proname IN ('canonical_party_id', 'canonicalise_party_id', 'canonicalise_related_party_id')`))
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM parties WHERE id = ?`, lower), "the data stays canonical (documented no-op)")
	require.NoError(t, m.Up(), "and up again")
}

// Two parties whose ids differ only in the form cannot be merged by SQL: the migration stops, says how
// many pairs and names no id (the message is logged).
func TestMigration000018_CollisionStopsWithoutNamingAnID(t *testing.T) {
	db, m := newMigrationDB(t)
	require.NoError(t, m.Migrate(17))
	const upper, lower = "0A1B2C3D-0000-4000-8000-ABCDEF012345", "0a1b2c3d-0000-4000-8000-abcdef012345"
	require.NoError(t, db.Exec(`INSERT INTO parties (id, type, status) VALUES (?, 'Individual', 'Active'), (?, 'Individual', 'Active')`, upper, lower).Error)

	err := m.Migrate(18)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "1 pair(s)")
	assert.NotContains(t, strings.ToLower(err.Error()), lower)
	assert.EqualValues(t, 2, countOf(t, db, `SELECT count(*) FROM parties`), "nothing was changed")
}

// The service's own constructors keep the form: a party read back through the repository carries the
// canonical id whatever form it was asked for.
func TestRepository_ReadsByAnyFormOfTheID(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	id := uuid.NewString()
	require.NoError(t, repo.CreateIndividual(ctx, newInd(id)))
	for _, form := range []string{strings.ToUpper(id), "{" + id + "}", " " + id + " ", strings.ReplaceAll(id, "-", "")} {
		p, err := repo.GetParty(ctx, form)
		require.NoError(t, err, form)
		assert.Equal(t, id, p.ID)
		_, err = repo.GetIndividual(ctx, form)
		require.NoError(t, err)
		found, err := repo.SearchParties(ctx, map[string]any{"search": form})
		require.NoError(t, err)
		require.Len(t, found, 1, form)
	}
	org := newOrg(uuid.NewString())
	require.NoError(t, repo.CreateOrganization(ctx, org))
	_, err := repo.GetOrganization(ctx, strings.ToUpper(org.ID))
	require.NoError(t, err)
	var _ domain.Repository = repo
}

// Migration 000020: a value wrapped in two arbitrary bytes is not a uuid, in SQL as in Go and in the
// Auth0 Action (google/uuid's Parse would take it), and a braced one still is.
func TestCanonicalPartyID_SQLRejectsWrappedForms(t *testing.T) {
	db, _ := setupTestDB(t)
	const id = "0a1b2c3d-0000-4000-8000-abcdef012345"
	for _, in := range []string{"x" + id + "y", "[" + id + "]", "(" + id + ")", "{" + id + "]", "{" + id, "\x01" + id + "\x7f"} {
		var got string
		require.NoError(t, db.Raw(`SELECT canonical_party_id(?)`, in).Scan(&got).Error, "%q", in)
		assert.Equal(t, in, got, "%q", in)
		assert.Equal(t, in, partyid.Canonical(in), "%q", in)
	}
	var got string
	require.NoError(t, db.Raw(`SELECT canonical_party_id(?)`, "{"+strings.ToUpper(id)+"}").Scan(&got).Error)
	assert.Equal(t, id, got)
}
