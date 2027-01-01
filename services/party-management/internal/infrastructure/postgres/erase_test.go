package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/party-management/internal/domain"
)

var allStatuses = []domain.PartyStatus{
	domain.PartyStatusInitialized, domain.PartyStatusActive, domain.PartyStatusDeletionPending, domain.PartyStatusDeleted,
}

func countOf(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
	return n
}

// dataTables are the tables that can hold a person (the outbox and the ledger are looked at on their own).
var dataTables = []string{
	"parties", "individuals", "organizations", "party_contact_mediums", "identifications", "related_parties",
	"party_characteristics", "external_references", "party_tax_exemptions", "party_attachments", "attachment_contents",
}

// mentions counts, per table, the rows whose JSON text contains needle (case-insensitive), the audit
// copies and the outbox included: this is "is the person still anywhere".
func mentions(t *testing.T, db *gorm.DB, needle string) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	like := "%" + needle + "%"
	for _, table := range dataTables {
		out[table] = countOf(t, db, fmt.Sprintf(`SELECT count(*) FROM %s x WHERE to_jsonb(x)::text ILIKE ?`, table), like)
	}
	out["outbox_events"] = countOf(t, db, `SELECT count(*) FROM outbox_events x WHERE to_jsonb(x)::text ILIKE ?`, like)
	out["audit.logged_actions"] = countOf(t, db, `SELECT count(*) FROM audit.logged_actions x WHERE to_jsonb(x)::text ILIKE ?`, like)
	for table, n := range out {
		if n == 0 {
			delete(out, table)
		}
	}
	return out
}

func ledgerHas(t *testing.T, db *gorm.DB, id string) bool {
	t.Helper()
	return countOf(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys.CustomerRef(id)) == 1
}

func asUser(user string) context.Context {
	return context.WithValue(context.Background(), domain.UserContextKey, user)
}

// A distinctive person: every personal value carries the marker, so a leak is found by one search.
func person(id, marker string) *domain.Individual {
	ind := newInd(id)
	ind.GivenName, ind.FamilyName, ind.MiddleName = "Given"+marker, "Family"+marker, "Middle"+marker
	ind.BirthDate, ind.Gender = "1980-01-02", "F"
	ind.ContactMediums[0].Value = marker + "@example.com"
	ind.ContactMediums = append(ind.ContactMediums, domain.ContactMedium{
		ID: uuid.NewString(), MediumType: "postal", Value: "home", Street1: "Street " + marker, City: "City" + marker, ValidForStart: time.Now(),
	})
	ind.Identifications[0].IdentificationID = "ID" + marker
	ind.RelatedParties[0].RelatedPartyName = "Rel" + marker
	ind.Characteristics[0].Value = "Char" + marker
	ind.ExternalReferences[0].ExternalReferenceID = "Ext" + marker
	ind.TaxExemptions[0].CertificateNumber = "Tax" + marker
	ind.Attachments[0].Name = "passport-" + marker + ".pdf"
	ind.Attachments[0].ContentData = []byte("bytes of " + marker)
	return ind
}

func confirmations(t *testing.T, db *gorm.DB) []erasure.Confirmation {
	t.Helper()
	var rows []outboxEventModel
	require.NoError(t, db.Where("routing_key = ?", erasure.ConfirmationRoutingKey).Order("created_at").Find(&rows).Error)
	out := make([]erasure.Confirmation, len(rows))
	for i, r := range rows {
		require.NoError(t, json.Unmarshal(r.Payload, &out[i]))
		assert.JSONEq(t, `{}`, string(r.Headers), "the confirmation names no user")
		assert.Equal(t, string(domain.StatusPending), r.Status)
	}
	return out
}

// Finalising a person erases it from every table, the attachment bytes included, and nothing the
// person wrote or was is left in a copy: the audit rows, the outbox rows (PERSONAL_DATA.md 3.2, 4).
func TestErasePerson_RemovesThePersonFromEveryTable(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	id := uuid.NewString()

	// The person writes as itself (the actor is its own id); a staff member edits later.
	ind := person(id, "zorqon")
	require.NoError(t, repo.CreateIndividual(asUser(id), ind))
	upd := *ind
	upd.FamilyName = "Changedzorqon"
	require.NoError(t, repo.UpdateIndividual(asUser("staff.bob"), &upd))
	org := newOrg(uuid.NewString())
	org.TradingName = "Other Trading"
	require.NoError(t, repo.CreateOrganization(asUser("staff.bob"), org))
	require.NotEmpty(t, mentions(t, db, "zorqon"))
	require.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM attachment_contents WHERE party_id = ?`, id))

	res, err := repo.ErasePerson(context.Background(), id, allStatuses...)

	require.NoError(t, err)
	assert.True(t, res.Found)
	for _, table := range []string{"parties", "individuals", "party_contact_mediums", "identifications", "related_parties",
		"party_characteristics", "external_references", "party_tax_exemptions", "party_attachments", "attachment_contents"} {
		assert.Positive(t, res.Counts[table], table)
	}
	assert.EqualValues(t, 2, res.Counts["party_contact_mediums"])
	assert.Zero(t, res.Counts["organizations"])
	assert.Positive(t, res.Counts["audit.logged_actions"])
	assert.Empty(t, mentions(t, db, "zorqon"), "nothing of the person is left, in a table, an audit copy or the outbox")
	assert.Empty(t, mentions(t, db, id))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, id),
		"the person's own writes name the tombstone, not the person")
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name LIKE 'erased-%'`))
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'staff.bob'`), "the staff's trail stays")
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM parties WHERE id = ?`, org.ID), "another party is untouched")
	assert.True(t, ledgerHas(t, db, id))

	// The erase itself is the system's, never the user of the command.
	// (An update replaces the child rows, so the staff's update also audits deletes of the child tables.)
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action = 'D' AND table_name IN ('parties', 'individuals') AND user_name <> ?`, audituser.SystemUser(serviceName)))
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action = 'D' AND user_name = ?`, audituser.SystemUser(serviceName)))
	for _, table := range []string{"party_contact_mediums", "identifications", "related_parties", "party_characteristics",
		"external_references", "party_tax_exemptions", "party_attachments"} {
		assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action = 'D' AND table_name = ? AND user_name = ?`, table, audituser.SystemUser(serviceName)),
			"the erase's delete of %s is audited as the system user", table)
	}

	cs := confirmations(t, db)
	require.Len(t, cs, 1)
	assert.Equal(t, erasure.OutcomeErased, cs[0].Outcome)
	assert.Equal(t, serviceName, cs[0].Service)
	assert.Equal(t, testKeys.CustomerRef(id), cs[0].CustomerRef)
	assert.Equal(t, res.Counts, cs[0].Counts)
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM outbox_events WHERE payload::text ILIKE ?`, "%"+id+"%"), "the confirmation carries the ref, never the id")
}

func TestErasePerson_Organization(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	org := newOrg(uuid.NewString())
	org.TradingName = "Zorqon Sole Trader"
	org.OrganizationType = "sole"
	require.NoError(t, repo.CreateOrganization(asUser("staff.bob"), org))

	res, err := repo.ErasePerson(context.Background(), org.ID, domain.PartyStatusActive)

	require.NoError(t, err)
	assert.EqualValues(t, 1, res.Counts["organizations"])
	assert.Zero(t, res.Counts["individuals"])
	assert.Empty(t, mentions(t, db, "zorqon"))
	assert.Empty(t, mentions(t, db, org.ID))
}

// The unique e-mail index is freed: the address can belong to a new party at once.
func TestErasePerson_FreesTheEmail(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	first := person(uuid.NewString(), "mailbox")
	require.NoError(t, repo.CreateIndividual(context.Background(), first))
	again := person(uuid.NewString(), "mailbox")
	require.Error(t, repo.CreateIndividual(context.Background(), again), "the address is taken while the person exists")

	_, err := repo.ErasePerson(context.Background(), first.ID, allStatuses...)
	require.NoError(t, err)

	require.NoError(t, repo.CreateIndividual(context.Background(), person(uuid.NewString(), "mailbox")))
}

// Other parties' references to the erased person lose the name and point at the tombstone; the rest
// of the other party stays.
func TestErasePerson_AnonymisesTheReferencesOfOtherParties(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	gone := newInd(uuid.NewString())
	gone.GivenName = "Zorqon"
	require.NoError(t, repo.CreateIndividual(ctx, gone))
	other := newInd(uuid.NewString())
	other.RelatedParties = []domain.RelatedParty{
		{ID: uuid.NewString(), RelatedPartyID: strings.ToUpper(gone.ID), RelatedPartyName: "Zorqon the employee", Role: "employee", ValidForStart: time.Now()},
		{ID: uuid.NewString(), RelatedPartyID: "someone-else", RelatedPartyName: "Else", Role: "friend", ValidForStart: time.Now()},
	}
	require.NoError(t, repo.CreateIndividual(ctx, other))
	require.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM related_parties WHERE related_party_id = ?`, gone.ID),
		"the reference is stored in the canonical form")

	res, err := repo.ErasePerson(ctx, gone.ID, allStatuses...)

	require.NoError(t, err)
	assert.EqualValues(t, 1, res.Counts["related_parties_inbound"])
	var refs []relatedPartyModel
	require.NoError(t, db.Where("party_id = ?", other.ID).Order("role").Find(&refs).Error)
	require.Len(t, refs, 2)
	assert.True(t, erasure.IsTombstoneID(refs[0].RelatedPartyID))
	assert.Empty(t, refs[0].RelatedPartyName)
	assert.Equal(t, "employee", refs[0].Role)
	assert.Equal(t, "Else", refs[1].RelatedPartyName)
	assert.Empty(t, mentions(t, db, "zorqon"))
}

// Outbox rows: the rows that name the person are scrubbed and never relayed again, the rows of other
// parties that list it too, the deletion saga's own events and unrelated rows stay.
func TestErasePerson_ScrubsTheOutbox(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	id, otherID := uuid.NewString(), uuid.NewString()
	require.NoError(t, repo.CreateIndividual(ctx, newInd(id)))
	insert := func(key, status, payload string, age time.Duration) string {
		rid := uuid.NewString()
		require.NoError(t, db.Exec(`INSERT INTO outbox_events (id, routing_key, payload, headers, status, created_at)
			VALUES (?, ?, ?::jsonb, '{"user":"u-1"}', ?, now() - ?::interval)`, rid, key, payload, status, erasure.IntervalArg(age)).Error)
		return rid
	}
	named := fmt.Sprintf(`{"id":%q,"givenName":"Zorqon"}`, id)
	pending := insert("evt.party.created", "PENDING", named, 0)
	failed := insert("evt.party.updated", "FAILED", named, 0)
	recent := insert("evt.party.updated", "PUBLISHED", named, time.Hour)
	old := insert("evt.party.updated", "PUBLISHED", named, 8*24*time.Hour)
	deleted := insert("evt.party.deleted", "PENDING", fmt.Sprintf(`{"id":%q}`, id), 0)
	state := insert("evt.party.stateChange", "PUBLISHED", fmt.Sprintf(`{"id":%q,"oldState":"DeletionPending","newState":"Deleted"}`, id), time.Hour)
	lists := insert("evt.party.updated", "PENDING", fmt.Sprintf(`{"id":%q,"relatedParties":[{"relatedPartyId":"x"},{"relatedPartyId":%q,"relatedPartyName":"Zorqon"}]}`, otherID, id), 0)
	listsNot := insert("evt.party.updated", "PENDING", fmt.Sprintf(`{"id":%q,"relatedParties":[{"relatedPartyId":"x","relatedPartyName":"Zorqon"}]}`, otherID), 0)
	notArray := insert("evt.party.updated", "PENDING", fmt.Sprintf(`{"id":%q,"relatedParties":"none"}`, otherID), 0)

	res, err := repo.ErasePerson(ctx, id, allStatuses...)

	require.NoError(t, err)
	assert.EqualValues(t, 4, res.Counts["outbox_events"], "the three waiting rows, the young published one and the listing one: not the old one")
	row := func(rid string) outboxEventModel {
		var m outboxEventModel
		require.NoError(t, db.First(&m, "id = ?", rid).Error)
		return m
	}
	for _, rid := range []string{pending, failed, lists} {
		m := row(rid)
		assert.JSONEq(t, `{"redacted": true}`, string(m.Payload))
		assert.Equal(t, "DEAD", m.Status, "a scrubbed row that was waiting is never relayed")
	}
	m := row(recent)
	assert.JSONEq(t, `{"redacted": true}`, string(m.Payload))
	assert.Equal(t, "PUBLISHED", m.Status)
	assert.Contains(t, string(row(old).Payload), "Zorqon", "older than the pruner's retention: the pruner deletes it")
	assert.Contains(t, string(row(deleted).Payload), id, "the saga's evt.party.deleted is kept: it carries the id only")
	assert.Equal(t, "PENDING", row(deleted).Status)
	assert.Contains(t, string(row(state).Payload), "newState")
	assert.Contains(t, string(row(listsNot).Payload), "Zorqon", "a related party of another id is not this person")
	assert.Contains(t, string(row(notArray).Payload), "none")
}

// A rerun finds nothing and confirms again; a party that never existed leaves no tombstone.
func TestErasePerson_IsIdempotentAndAGhostLeavesNoTombstone(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	id := uuid.NewString()
	require.NoError(t, repo.CreateIndividual(ctx, newInd(id)))
	first, err := repo.ErasePerson(ctx, id, allStatuses...)
	require.NoError(t, err)

	second, err := repo.ErasePerson(ctx, id, allStatuses...)

	require.NoError(t, err)
	assert.False(t, second.Found)
	assert.True(t, first.Found)
	assert.Zero(t, second.Counts["parties"])
	cs := confirmations(t, db)
	require.Len(t, cs, 2)
	assert.Equal(t, erasure.OutcomeErased, cs[0].Outcome)
	assert.Equal(t, erasure.OutcomeNothingFound, cs[1].Outcome)
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM erased_customers`), "one tombstone")

	ghost := uuid.NewString()
	_, err = repo.ErasePerson(ctx, ghost, allStatuses...)
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.False(t, ledgerHas(t, db, ghost), "an id that never existed cannot be blocked by a stray command")
	assert.Len(t, confirmations(t, db), 2)
}

// The status is checked under the lock: an erase of a party that went back to Active does nothing.
func TestErasePerson_RefusesAStatusItWasNotAskedToErase(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	ind := newInd(uuid.NewString()) // Active
	require.NoError(t, repo.CreateIndividual(ctx, ind))

	_, err := repo.ErasePerson(ctx, ind.ID, domain.PartyStatusDeletionPending, domain.PartyStatusDeleted)

	require.ErrorIs(t, err, domain.ErrNotErasable)
	_, getErr := repo.GetParty(ctx, ind.ID)
	require.NoError(t, getErr)
	assert.False(t, ledgerHas(t, db, ind.ID))
	_, err = repo.ErasePerson(ctx, ind.ID)
	require.ErrorIs(t, err, domain.ErrNotErasable, "no erasable status at all erases nothing")
}

func TestErasePerson_RejectsAnInvalidID(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	for _, id := range []string{"", "   ", strings.Repeat("x", 256)} {
		_, err := repo.ErasePerson(context.Background(), id, allStatuses...)
		require.ErrorIs(t, err, erasure.ErrInvalidCustomerID, "%.10q", id)
	}
}

// The id may arrive in any form of a uuid: the rows are stored canonical and an erase by another form
// of the id finds them (PERSONAL_DATA.md 4.13), and so does the ledger check.
func TestErasePerson_FindsThePersonWhateverTheFormOfTheID(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	lower := uuid.NewString()
	ind := person(strings.ToUpper(lower), "formed")
	require.NoError(t, repo.CreateIndividual(asUser(strings.ToUpper(lower)), ind))
	require.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM parties WHERE id = ?`, lower), "stored canonical")
	assert.Equal(t, lower, ind.ID)
	assert.Equal(t, lower, ind.ContactMediums[0].PartyID)
	assert.Positive(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, lower), "the actor is recorded canonical")
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, strings.ToUpper(lower)))

	_, err := repo.ErasePerson(ctx, "{"+strings.ToUpper(lower)+"}", allStatuses...)

	require.NoError(t, err)
	assert.Empty(t, mentions(t, db, "formed"))
	assert.Empty(t, mentions(t, db, lower))
	assert.Zero(t, countOf(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, lower))
	erased, err := repo.IsErased(ctx, "urn:uuid:"+lower)
	require.NoError(t, err)
	assert.True(t, erased)
}

// A command or event that arrives after the erase must not recreate the person (4.5): create, update
// and the attachment upload that rides on them are refused, and nothing is written.
func TestWrites_AfterTheEraseAreRefused(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	id := uuid.NewString()
	live := person(id, "latewrite")
	require.NoError(t, repo.CreateIndividual(ctx, live))
	_, err := repo.ErasePerson(ctx, id, allStatuses...)
	require.NoError(t, err)

	again := person(strings.ToUpper(id), "latewrite")
	require.ErrorIs(t, repo.CreateIndividual(ctx, again), domain.ErrPartyErased)
	org := newOrg(id)
	require.ErrorIs(t, repo.CreateOrganization(ctx, org), domain.ErrPartyErased)
	upload := person(id, "latewrite")
	upload.Attachments = withContent(uuid.NewString(), "late upload")
	require.ErrorIs(t, repo.UpdateIndividual(ctx, upload), domain.ErrPartyErased)
	require.ErrorIs(t, repo.UpdateOrganization(ctx, org), domain.ErrPartyErased)

	assert.Empty(t, mentions(t, db, "latewrite"))
	assert.Empty(t, mentions(t, db, id))
	erased, err := repo.IsErased(ctx, id)
	require.NoError(t, err)
	assert.True(t, erased)
	other, err := repo.IsErased(ctx, uuid.NewString())
	require.NoError(t, err)
	assert.False(t, other)
}

// The erase races with updates and creates of the same person: whichever order they run in, no row,
// attachment byte or audit copy of the person survives (the advisory lock serialises them).
func TestErasePerson_RacesWithWritesWithoutLeavingThePerson(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	for round := range 12 {
		id := uuid.NewString()
		marker := fmt.Sprintf("race%d", round)
		first := person(id, marker)
		require.NoError(t, repo.CreateIndividual(ctx, first))
		upd := person(id, marker)
		upd.Attachments = withContent(uuid.NewString(), "bytes "+marker)
		create := person(id, marker)

		errs := runParallel(
			func() error { return repo.UpdateIndividual(ctx, upd) },
			func() error { _, err := repo.ErasePerson(ctx, id, allStatuses...); return err },
			func() error { return repo.CreateIndividual(ctx, create) },
		)

		require.NoError(t, errs[1], "the erase always completes")
		for _, err := range []error{errs[0], errs[2]} {
			assert.True(t, expected(err) || isDuplicate(err), "unexpected error: %v", err)
		}
		assert.Empty(t, mentions(t, db, marker), "round %d", round)
		assert.Empty(t, mentions(t, db, id), "round %d", round)
	}
}

func isDuplicate(err error) bool {
	return err != nil && strings.Contains(err.Error(), "SQLSTATE 23505")
}

// Two erases of the same person at once both succeed and leave one tombstone.
func TestErasePerson_TwoErasesAtOnce(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	id := uuid.NewString()
	require.NoError(t, repo.CreateIndividual(ctx, newInd(id)))
	var wg sync.WaitGroup
	results := make([]domain.ErasureResult, 2)
	errs := make([]error, 2)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = repo.ErasePerson(ctx, id, allStatuses...)
		}()
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	assert.True(t, results[0].Found != results[1].Found, "exactly one run found the person")
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM erased_customers`))
}

func TestDeletedPartyIDs_ListsTheSoftDeletedInPages(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	var want []string
	for i := range 3 {
		ind := newInd(fmt.Sprintf("sd-%d", i))
		ind.Status = string(domain.PartyStatusDeleted)
		require.NoError(t, repo.CreateIndividual(ctx, ind))
		want = append(want, ind.ID)
	}
	require.NoError(t, repo.CreateIndividual(ctx, newInd("sd-live")))

	page, err := repo.DeletedPartyIDs(ctx, "", 2)
	require.NoError(t, err)
	assert.Equal(t, want[:2], page)
	page, err = repo.DeletedPartyIDs(ctx, page[1], 2)
	require.NoError(t, err)
	assert.Equal(t, want[2:], page)

	f := newFaultDB(t)
	f.arm(fault{op: "query", table: "parties"})
	_, err = NewPartyRepository(f.DB, testKeys, testOutboxRetention).DeletedPartyIDs(ctx, "", 2)
	require.ErrorIs(t, err, errInjected)
}

// Every statement of the erase and of the guard can fail, and a failure leaves the person intact and
// untombstoned (one transaction), never half erased.
func TestErasePerson_FailuresRollBack(t *testing.T) {
	db, _ := setupTestDB(t)
	f := newFaultDB(t)
	repo := NewPartyRepository(f.DB, testKeys, testOutboxRetention)
	ctx := context.Background()

	faults := map[string]fault{
		"set_config":         {op: "raw", sql: "set_config"},
		"advisory lock":      {op: "raw", sql: "pg_advisory_xact_lock"},
		"party lookup":       {op: "query", table: "parties"},
		"inbound references": {op: "raw", sql: "UPDATE related_parties SET related_party_id"},
		"audit redaction":    {op: "query", sql: "audit.redact_subject"},
		"outbox scrub":       {op: "raw", sql: "UPDATE outbox_events"},
		"external lookup":    {op: "query", sql: "ref_type <>"},
		"tombstone":          {op: "raw", sql: "INSERT INTO erased_customers"},
		"confirmation":       {op: "create", table: "outbox_events"},
	}
	for _, table := range eraseTables {
		faults["delete "+table.name] = fault{op: "raw", sql: strings.Replace(table.sql, "?", "$1", 1)}
	}
	for name, x := range faults {
		t.Run(name, func(t *testing.T) {
			defer f.disarm()
			ind := person(uuid.NewString(), "rollback"+strings.ReplaceAll(name, " ", ""))
			require.NoError(t, NewPartyRepository(db, testKeys, testOutboxRetention).CreateIndividual(ctx, ind))
			f.arm(x)

			_, err := repo.ErasePerson(ctx, ind.ID, allStatuses...)

			require.ErrorIs(t, err, errInjected)
			assert.NotErrorIs(t, err, domain.ErrNotFound)
			f.disarm()
			_, getErr := repo.GetIndividual(ctx, ind.ID)
			require.NoError(t, getErr, "a failed erase rolls back")
			assert.False(t, ledgerHas(t, db, ind.ID))
			assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM attachment_contents WHERE party_id = ?`, ind.ID))
		})
	}

	t.Run("ledger lookup of a party that is gone", func(t *testing.T) {
		defer f.disarm()
		f.arm(fault{op: "query", sql: "FROM erased_customers"})
		_, err := repo.ErasePerson(ctx, uuid.NewString(), allStatuses...)
		require.ErrorIs(t, err, errInjected)
	})
}

// The guard in front of every write fails closed: a database failure while taking the lock or
// reading the ledger is an error and writes nothing.
func TestWriteGuard_FailuresWriteNothing(t *testing.T) {
	db, _ := setupTestDB(t)
	f := newFaultDB(t)
	repo := NewPartyRepository(f.DB, testKeys, testOutboxRetention)
	plain := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	live := newInd(uuid.NewString())
	require.NoError(t, plain.CreateIndividual(ctx, live))

	for name, x := range map[string]fault{
		"lock":   {op: "raw", sql: "pg_advisory_xact_lock"},
		"ledger": {op: "query", sql: "FROM erased_customers"},
	} {
		t.Run(name, func(t *testing.T) {
			defer f.disarm()
			f.arm(x)
			fresh := newInd(uuid.NewString())

			require.ErrorIs(t, repo.CreateIndividual(ctx, fresh), errInjected)
			require.ErrorIs(t, repo.UpdateIndividual(ctx, live), errInjected)
			_, err := repo.IsErased(ctx, live.ID)
			require.ErrorIs(t, err, errInjected)
			assertNoParty(t, db, fresh.ID)
		})
	}
}

// The confirmation of an erase goes to privacy.events and carries no user, whatever header a stored
// row holds; every other event keeps going to tmf.events with its user.
func TestOutboxWorker_RoutesTheConfirmationToThePrivacyExchange(t *testing.T) {
	db, _ := setupTestDB(t)
	outboxRepo := NewOutboxRepository(db)
	ctx := context.Background()
	type call struct {
		exchange, key string
		user          any
	}
	var calls []call
	pub := &mockRabbitPublisher{publishFn: func(c context.Context, exchange, key string, _ any) error {
		calls = append(calls, call{exchange, key, c.Value(rabbitmq.ContextKeyUser)})
		return nil
	}}
	save := func(key string) {
		require.NoError(t, outboxRepo.Save(ctx, &domain.OutboxEvent{
			ID: uuid.NewString(), RoutingKey: key, Payload: []byte(`{}`), Headers: []byte(`{"user":"someone"}`), Status: domain.StatusPending,
		}))
	}
	save(erasure.ConfirmationRoutingKey)
	save("evt.party.updated")

	NewOutboxWorker(outboxRepo, pub).processBatch(ctx)

	require.Len(t, calls, 2)
	byKey := map[string]call{calls[0].key: calls[0], calls[1].key: calls[1]}
	assert.Equal(t, call{erasure.ConfirmationExchange, erasure.ConfirmationRoutingKey, nil}, byKey[erasure.ConfirmationRoutingKey])
	assert.Equal(t, call{"tmf.events", "evt.party.updated", "someone"}, byKey["evt.party.updated"])
}

// A party whose attachments live in an external store (ref_type S3, a URL or a key) leaves objects
// this service cannot delete: the confirmation counts them, so it never claims a complete erasure
// silently, and the references are logged once, with the hash of the id and never the id, so the
// operator can delete the objects (docs/ERASURE_RUNBOOK.md). Internal attachments are not counted.
func TestErasePerson_CountsAndLogsTheExternalAttachmentObjectsLeftBehind(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	id := uuid.NewString()
	ind := person(id, "extern")
	ind.Attachments = append(ind.Attachments,
		domain.Attachment{ID: uuid.NewString(), Name: "scan.pdf", MimeType: "application/pdf", RefType: "S3", RefID: "s3://bucket/key-one"},
		domain.Attachment{ID: uuid.NewString(), Name: "scan2.pdf", MimeType: "application/pdf", RefID: "https://files.example/two"})
	require.NoError(t, repo.CreateIndividual(ctx, ind))
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(prev)

	res, err := repo.ErasePerson(ctx, id, allStatuses...)

	require.NoError(t, err)
	assert.EqualValues(t, 2, res.Counts["external_attachments_left"])
	cs := confirmations(t, db)
	require.Len(t, cs, 1)
	assert.Equal(t, erasure.OutcomeErased, cs[0].Outcome)
	assert.EqualValues(t, 2, cs[0].Counts["external_attachments_left"])
	out := logs.String()
	assert.Contains(t, out, "s3://bucket/key-one")
	assert.Contains(t, out, "https://files.example/two")
	assert.Contains(t, out, testKeys.CustomerRef(id))
	assert.NotContains(t, out, id, "the log never names the person")

	// A rerun finds no row and logs nothing.
	logs.Reset()
	again, err := repo.ErasePerson(ctx, id, allStatuses...)
	require.NoError(t, err)
	assert.NotContains(t, again.Counts, "external_attachments_left")
	assert.Empty(t, logs.String())
}

// A person with internal attachments only leaves nothing outside the database: no count, no log.
func TestErasePerson_InternalAttachmentsOnlyLeaveNoExternalCount(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	id := uuid.NewString()
	require.NoError(t, repo.CreateIndividual(context.Background(), person(id, "intern")))

	res, err := repo.ErasePerson(context.Background(), id, allStatuses...)

	require.NoError(t, err)
	assert.NotContains(t, res.Counts, "external_attachments_left")
}

// Several replicas sweep the same soft-deleted party at once, each as the sweep does: IsErased, then
// ErasePerson, in one transaction. The advisory lock serialises them, so exactly one erases (and queues
// one confirmation) and the others find the ledger entry and skip.
func TestErasePerson_MultiReplicaSweepErasesOnce(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	tm := NewTransactionManager(db)
	ctx := context.Background()
	ind := newInd(uuid.NewString())
	ind.Status = string(domain.PartyStatusDeleted)
	require.NoError(t, repo.CreateIndividual(ctx, ind))

	const replicas = 6
	var erased, skipped atomic.Int32
	fns := make([]func() error, replicas)
	for i := range fns {
		fns[i] = func() error {
			return tm.Run(ctx, func(txCtx context.Context) error {
				done, err := repo.IsErased(txCtx, ind.ID)
				if err != nil {
					return err
				}
				if done {
					skipped.Add(1)
					return nil
				}
				res, err := repo.ErasePerson(txCtx, ind.ID, domain.PartyStatusDeleted)
				if err == nil && res.Found {
					erased.Add(1)
				}
				return err
			})
		}
	}
	for _, err := range runParallel(fns...) {
		require.NoError(t, err)
	}

	assert.EqualValues(t, 1, erased.Load(), "exactly one replica erases")
	assert.EqualValues(t, replicas-1, skipped.Load(), "the others skip")
	assert.Len(t, confirmations(t, db), 1, "one confirmation in the outbox")
	assert.EqualValues(t, 1, countOf(t, db, `SELECT count(*) FROM erased_customers`))
}
