package postgres

import (
	"context"
	"testing"
	"time"

	"tmf/services/party-management/internal/domain"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Characterisation tests: they pin the persisted behaviour (tables, columns, round trips) so the
// domain/persistence split cannot change what is stored.

func richIndividual(id string) *domain.Individual {
	start := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	return &domain.Individual{
		Party: domain.Party{
			ID: id, Type: domain.PartyTypeIndividual, Href: "/party/" + id, Status: "Active",
			ContactMediums: []domain.ContactMedium{{
				ID: uuid.NewString(), MediumType: "postal", Preferred: true, Value: "home",
				Street1: "s1", Street2: "s2", City: "c", StateOrProvince: "st", Postcode: "pc", Country: "DE",
				ValidForStart: start, ValidForEnd: &end,
			}},
			Identifications: []domain.Identification{{
				ID: uuid.NewString(), IdentificationType: "passport", IdentificationID: "P1", IssuingAuthority: "auth",
				IssuingDate: start, ValidForStart: start, ValidForEnd: &end,
			}},
			RelatedParties: []domain.RelatedParty{{
				ID: uuid.NewString(), RelatedPartyID: "rp", RelatedPartyName: "Rel", Role: "parent",
				Permissions: []string{"read", "write"}, ValidForStart: start, ValidForEnd: &end,
			}},
			Characteristics: []domain.PartyCharacteristic{{ID: uuid.NewString(), Name: "n", Value: "v", ValueType: "string"}},
			ExternalReferences: []domain.ExternalReference{{
				ID: uuid.NewString(), ExternalSystemID: "crm", ExternalReferenceID: "ext-" + id,
			}},
			TaxExemptions: []domain.TaxExemption{{
				ID: uuid.NewString(), CertificateNumber: "cert", IssuingJurisdiction: "DE", ValidForStart: start, ValidForEnd: &end,
			}},
			Attachments: []domain.Attachment{
				{ID: uuid.NewString(), Name: "a.txt", MimeType: "text/plain", AttachmentType: "doc", ContentData: []byte("hello")},
				{ID: uuid.NewString(), Name: "b", MimeType: "text/plain", AttachmentType: "doc", RefType: "S3", RefID: "s3://b"},
			},
		},
		GivenName: "Ada", FamilyName: "Lovelace", MiddleName: "K", BirthDate: "1815-12-10", Gender: "F",
	}
}

func TestCharacterization_IndividualRoundTrip(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	id := "char-ind-" + uuid.NewString()

	in := richIndividual(id)
	require.NoError(t, repo.CreateIndividual(ctx, in))
	assert.False(t, in.CreatedAt.IsZero())

	got, err := repo.GetIndividual(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "Ada", got.GivenName)
	assert.Equal(t, "Lovelace", got.FamilyName)
	assert.Equal(t, "K", got.MiddleName)
	assert.Equal(t, "1815-12-10", got.BirthDate)
	assert.Equal(t, "F", got.Gender)
	assert.Equal(t, "/party/"+id, got.Href)
	assert.Equal(t, "Active", got.Status)
	assert.Equal(t, domain.PartyTypeIndividual, got.Type)

	require.Len(t, got.ContactMediums, 1)
	cm := got.ContactMediums[0]
	assert.Equal(t, id, cm.PartyID)
	assert.True(t, cm.Preferred)
	assert.Equal(t, "DE", cm.Country)
	require.NotNil(t, cm.ValidForEnd)
	assert.True(t, in.ContactMediums[0].ValidForEnd.Equal(*cm.ValidForEnd))
	assert.True(t, in.ContactMediums[0].ValidForStart.Equal(cm.ValidForStart))

	require.Len(t, got.Identifications, 1)
	assert.Equal(t, "auth", got.Identifications[0].IssuingAuthority)
	require.Len(t, got.RelatedParties, 1)
	assert.Equal(t, []string{"read", "write"}, got.RelatedParties[0].Permissions)
	require.Len(t, got.Characteristics, 1)
	assert.Equal(t, "string", got.Characteristics[0].ValueType)
	require.Len(t, got.ExternalReferences, 1)
	assert.Equal(t, "crm", got.ExternalReferences[0].ExternalSystemID)
	require.Len(t, got.TaxExemptions, 1)
	assert.Equal(t, "cert", got.TaxExemptions[0].CertificateNumber)

	require.Len(t, got.Attachments, 2)
	byName := map[string]domain.Attachment{}
	for _, a := range got.Attachments {
		byName[a.Name] = a
		assert.Equal(t, id, a.OwnerID)
	}
	assert.Equal(t, "Internal", byName["a.txt"].RefType)
	assert.Equal(t, []byte("hello"), byName["a.txt"].ContentData)
	assert.Equal(t, "S3", byName["b"].RefType)
	assert.Nil(t, byName["b"].ContentData)

	// GetParty returns the same base row and children.
	p, err := repo.GetParty(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, id, p.ID)
	assert.Len(t, p.ContactMediums, 1)
	assert.Len(t, p.Attachments, 2)

	// Update replaces the children and changes the specifics.
	got.GivenName = "Augusta"
	got.Status = "Deleted"
	got.ContactMediums = nil
	got.Attachments = nil
	require.NoError(t, repo.UpdateIndividual(ctx, got))
	upd, err := repo.GetIndividual(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "Augusta", upd.GivenName)
	assert.Equal(t, "Deleted", upd.Status)
	assert.Empty(t, upd.ContactMediums)
	assert.Empty(t, upd.Attachments)
	assert.Len(t, upd.Identifications, 1)

	found, err := repo.SearchParties(ctx, map[string]any{"id": id})
	require.NoError(t, err)
	require.Len(t, found, 1)
	assert.Equal(t, "Deleted", found[0].Status)

	require.NoError(t, repo.DeleteParty(ctx, id))
	_, err = repo.GetParty(ctx, id)
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestCharacterization_OrganizationRoundTrip(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	id := "char-org-" + uuid.NewString()

	org := &domain.Organization{
		Party:       domain.Party{ID: id, Type: domain.PartyTypeOrganization, Status: "Active"},
		TradingName: "Acme", IsLegalEntity: true, OrganizationType: "Company",
	}
	require.NoError(t, repo.CreateOrganization(ctx, org))
	got, err := repo.GetOrganization(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "Acme", got.TradingName)
	assert.True(t, got.IsLegalEntity)
	assert.Equal(t, "Company", got.OrganizationType)

	got.TradingName = "Acme2"
	require.NoError(t, repo.UpdateOrganization(ctx, got))
	again, err := repo.GetOrganization(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "Acme2", again.TradingName)
}

// TestCharacterization_TablesAndColumns reads every persisted table with raw SQL, pinning the
// table and column names the persistence models must keep mapping to.
func TestCharacterization_TablesAndColumns(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	ctx := context.Background()
	id := "char-cols-" + uuid.NewString()
	require.NoError(t, repo.CreateIndividual(ctx, richIndividual(id)))

	queries := map[string]string{
		"parties":               "SELECT id, type, href, status, created_at, updated_at FROM parties WHERE id = ?",
		"party_contact_mediums": "SELECT id, party_id, medium_type, preferred, value, street1, street2, city, state_or_province, postcode, country, valid_for_start, valid_for_end, created_at, updated_at FROM party_contact_mediums WHERE party_id = ?",
		"identifications":       "SELECT id, party_id, identification_type, identification_id, issuing_authority, issuing_date, valid_for_start, valid_for_end, created_at, updated_at FROM identifications WHERE party_id = ?",
		"related_parties":       "SELECT id, party_id, related_party_id, related_party_name, role, permissions, valid_for_start, valid_for_end, created_at, updated_at FROM related_parties WHERE party_id = ?",
		"party_characteristics": "SELECT id, party_id, name, value, value_type, created_at, updated_at FROM party_characteristics WHERE party_id = ?",
		"external_references":   "SELECT id, party_id, external_system_id, external_reference_id, created_at, updated_at FROM external_references WHERE party_id = ?",
		"party_tax_exemptions":  "SELECT id, party_id, certificate_number, issuing_jurisdiction, valid_for_start, valid_for_end, created_at, updated_at FROM party_tax_exemptions WHERE party_id = ?",
		"party_attachments":     "SELECT id, owner_id, name, mime_type, attachment_type, ref_type, ref_id, created_at, updated_at FROM party_attachments WHERE owner_id = ?",
		"individuals":           "SELECT id, given_name, family_name, middle_name, birth_date, gender FROM individuals WHERE id = ?",
	}
	for table, q := range queries {
		var n int
		rows, err := db.Raw(q, id).Rows()
		require.NoErrorf(t, err, "table %s", table)
		for rows.Next() {
			n++
		}
		require.NoError(t, rows.Close())
		assert.Greaterf(t, n, 0, "table %s has a row", table)
	}

	var contentRows int
	require.NoError(t, db.Raw("SELECT count(*) FROM attachment_contents ac JOIN party_attachments pa ON pa.ref_id = ac.id::text WHERE pa.owner_id = ?", id).Scan(&contentRows).Error)
	assert.Equal(t, 1, contentRows)
	var data []byte
	require.NoError(t, db.Raw("SELECT ac.data FROM attachment_contents ac JOIN party_attachments pa ON pa.ref_id = ac.id::text WHERE pa.owner_id = ?", id).Row().Scan(&data))
	assert.Equal(t, []byte("hello"), data)
}

func TestCharacterization_OutboxRoundTrip(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewOutboxRepository(db)
	ctx := context.Background()
	id := uuid.NewString()

	ev := &domain.OutboxEvent{
		ID: id, RoutingKey: "evt.char", Payload: []byte(`{"a":1}`), Headers: []byte(`{"user":"u"}`), Status: domain.StatusPending,
	}
	require.NoError(t, repo.Save(ctx, ev))

	pending, err := repo.FetchPending(ctx, 1000)
	require.NoError(t, err)
	var got *domain.OutboxEvent
	for i := range pending {
		if pending[i].ID == id {
			got = &pending[i]
		}
	}
	require.NotNil(t, got)
	assert.Equal(t, "evt.char", got.RoutingKey)
	assert.JSONEq(t, `{"a":1}`, string(got.Payload))
	assert.JSONEq(t, `{"user":"u"}`, string(got.Headers))
	assert.Equal(t, domain.StatusPending, got.Status)
	assert.False(t, got.CreatedAt.IsZero())
	assert.Nil(t, got.ProcessedAt)

	require.NoError(t, repo.MarkAsProcessed(ctx, id))
	var status string
	var processed *time.Time
	row := db.Raw("SELECT status, processed_at FROM outbox_events WHERE id = ?", id).Row()
	require.NoError(t, row.Scan(&status, &processed))
	assert.Equal(t, "PUBLISHED", status)
	assert.NotNil(t, processed)
}
