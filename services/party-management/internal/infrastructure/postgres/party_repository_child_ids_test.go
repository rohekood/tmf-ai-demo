package postgres

import (
	"context"
	"errors"
	"slices"
	"testing"

	"tmf/services/party-management/internal/domain"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var childTables = []string{"party_contact_mediums", "identifications", "related_parties",
	"party_characteristics", "external_references", "party_tax_exemptions"}

func storedChildIDs(t *testing.T, repo *PartyRepository, id string) map[string][]string {
	t.Helper()
	p, err := repo.GetParty(context.Background(), id)
	require.NoError(t, err)
	out := map[string][]string{}
	for _, c := range p.ContactMediums {
		out["party_contact_mediums"] = append(out["party_contact_mediums"], c.ID)
	}
	for _, c := range p.Identifications {
		out["identifications"] = append(out["identifications"], c.ID)
	}
	for _, c := range p.RelatedParties {
		out["related_parties"] = append(out["related_parties"], c.ID)
	}
	for _, c := range p.Characteristics {
		out["party_characteristics"] = append(out["party_characteristics"], c.ID)
	}
	for _, c := range p.ExternalReferences {
		out["external_references"] = append(out["external_references"], c.ID)
	}
	for _, c := range p.TaxExemptions {
		out["party_tax_exemptions"] = append(out["party_tax_exemptions"], c.ID)
	}
	return out
}

func isPKViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// A child id that belongs to another party used to fail with 23505 (ALREADY_EXISTS, 409): an
// existence oracle. It is now regenerated, for every child table, on create and on update; a
// free id and the party's own ids are kept; the reply is the same whether the id was taken.
func TestChildIDs_ForeignIDRegenerated(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	foreign, free := uuid.NewString(), uuid.NewString()
	victim := newInd("cid-victim")
	childRowSets(&victim.Party, []string{foreign}, false)
	require.NoError(t, repo.CreateIndividual(ctx, victim))

	// Create: one taken and one free id.
	other := newOrg("cid-other")
	childRowSets(&other.Party, []string{foreign, free}, false)
	require.NoError(t, repo.CreateOrganization(ctx, other), "a foreign id must not be rejected")
	for table, ids := range storedChildIDs(t, repo, other.ID) {
		assert.Len(t, ids, 2, table)
		assert.Contains(t, ids, free, table)
		assert.NotContains(t, ids, foreign, table)
	}
	// The caller sees the stored ids, not the foreign one.
	assert.NotEqual(t, foreign, other.ContactMediums[0].ID)
	assert.Equal(t, free, other.ContactMediums[1].ID)

	// The victim is untouched.
	for table, ids := range storedChildIDs(t, repo, victim.ID) {
		assert.Equal(t, []string{foreign}, ids, table)
	}

	// Update: the owner's own ids are kept, a newly sent foreign id is regenerated.
	own := storedChildIDs(t, repo, other.ID)
	got, err := repo.GetOrganization(ctx, other.ID)
	require.NoError(t, err)
	got.ContactMediums = append(got.ContactMediums, domain.ContactMedium{ID: foreign, MediumType: "phone", Value: "1"})
	got.TaxExemptions = append(got.TaxExemptions, domain.TaxExemption{ID: foreign, CertificateNumber: "Z", IssuingJurisdiction: "DE"})
	require.NoError(t, repo.UpdateOrganization(ctx, got))
	after := storedChildIDs(t, repo, other.ID)
	for _, table := range childTables {
		for _, id := range own[table] {
			assert.Contains(t, after[table], id, "%s: the owner's own id is kept", table)
		}
		assert.NotContains(t, after[table], foreign, table)
	}
	assert.Len(t, after["party_contact_mediums"], 3)
	assert.Len(t, after["party_tax_exemptions"], 3)
	for table, ids := range storedChildIDs(t, repo, victim.ID) {
		assert.Equal(t, []string{foreign}, ids, table)
	}
}

// The outcome for a taken id and for a free id is the same: success and a different shape of
// nothing to learn from. Rows written are still sorted by their final ids.
func TestChildIDs_NoExistenceOracle(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	taken := uuid.NewString()
	victim := newInd("oracle-victim")
	childRowSets(&victim.Party, []string{taken}, false)
	require.NoError(t, repo.CreateIndividual(ctx, victim))

	for name, id := range map[string]string{"taken": taken, "free": uuid.NewString()} {
		p := newOrg("oracle-" + name)
		childRowSets(&p.Party, []string{id}, false)
		err := repo.CreateOrganization(ctx, p)
		require.NoError(t, err, name)
		assert.False(t, isPKViolation(err), name)
	}
	for table, ids := range storedChildIDs(t, repo, "oracle-taken") {
		assert.Len(t, ids, 1, table)
		assert.NotEqual(t, taken, ids[0], table)
	}
	// Written rows are in ascending id order for the final ids.
	assert.True(t, slices.IsSorted(sortedIDs(t, repo, "oracle-free")))
}

func sortedIDs(t *testing.T, repo *PartyRepository, id string) []string {
	t.Helper()
	return storedChildIDs(t, repo, id)["party_contact_mediums"]
}

// A foreign id that appears twice in one payload gets two fresh ids.
func TestChildIDs_ForeignIDTwiceInPayload(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()

	taken := uuid.NewString()
	victim := newInd("dup-victim")
	childRowSets(&victim.Party, []string{taken}, false)
	require.NoError(t, repo.CreateIndividual(ctx, victim))

	p := newOrg("dup-other")
	childRowSets(&p.Party, []string{taken, taken}, false)
	p.ContactMediums[1].Value = "second@example.com" // emails are unique
	require.NoError(t, repo.CreateOrganization(ctx, p))
	ids := storedChildIDs(t, repo, p.ID)["identifications"]
	require.Len(t, ids, 2)
	assert.NotEqual(t, ids[0], ids[1])
}
