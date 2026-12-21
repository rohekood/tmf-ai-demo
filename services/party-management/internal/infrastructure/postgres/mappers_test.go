package postgres

import (
	"testing"
	"time"

	"tmf/services/party-management/internal/domain"

	"github.com/stretchr/testify/assert"
)

func TestTableNames(t *testing.T) {
	assert.Equal(t, "parties", partyModel{}.TableName())
	assert.Equal(t, "party_contact_mediums", contactMediumModel{}.TableName())
	assert.Equal(t, "identifications", identificationModel{}.TableName())
	assert.Equal(t, "related_parties", relatedPartyModel{}.TableName())
	assert.Equal(t, "party_characteristics", partyCharacteristicModel{}.TableName())
	assert.Equal(t, "external_references", externalReferenceModel{}.TableName())
	assert.Equal(t, "party_tax_exemptions", taxExemptionModel{}.TableName())
	assert.Equal(t, "party_attachments", attachmentModel{}.TableName())
	assert.Equal(t, "attachment_contents", attachmentContentModel{}.TableName())
	assert.Equal(t, "outbox_events", outboxEventModel{}.TableName())
}

func TestNewIDIfEmpty(t *testing.T) {
	assert.Equal(t, "keep", newIDIfEmpty("keep"))
	generated := newIDIfEmpty("")
	assert.NotEmpty(t, generated)
	assert.NotEqual(t, generated, newIDIfEmpty(""))
}

func TestMapSlice_PreservesNil(t *testing.T) {
	double := func(i int) int { return i * 2 }
	assert.Nil(t, mapSlice(nil, double))
	assert.Equal(t, []int{2, 4}, mapSlice([]int{1, 2}, double))
}

func TestPartyMapping_RoundTrip(t *testing.T) {
	now := time.Now()
	end := now.Add(time.Hour)
	in := domain.Party{
		ID: "p", Type: domain.PartyTypeOrganization, Href: "h", Status: "Active", CreatedAt: now, UpdatedAt: now,
		ContactMediums:     []domain.ContactMedium{{ID: "c", PartyID: "p", MediumType: "email", Value: "v", ValidForStart: now, ValidForEnd: &end}},
		Identifications:    []domain.Identification{{ID: "i", PartyID: "p", IdentificationID: "x"}},
		RelatedParties:     []domain.RelatedParty{{ID: "r", PartyID: "p", Permissions: []string{"a"}}},
		Characteristics:    []domain.PartyCharacteristic{{ID: "ch", PartyID: "p", Name: "n"}},
		ExternalReferences: []domain.ExternalReference{{ID: "e", PartyID: "p", ExternalSystemID: "s"}},
		TaxExemptions:      []domain.TaxExemption{{ID: "t", PartyID: "p", CertificateNumber: "c"}},
		Attachments:        []domain.Attachment{{ID: "a", OwnerID: "p", Name: "n", RefType: "S3", RefID: "u", CreatedAt: now}},
	}

	// The base mapping leaves the children out; the child mappers carry them.
	base := partyToModel(in)
	assert.Nil(t, base.ContactMediums)
	assert.Equal(t, "Organization", base.Type)

	full := base
	full.ContactMediums = mapSlice(in.ContactMediums, contactMediumToModel)
	full.Identifications = mapSlice(in.Identifications, identificationToModel)
	full.RelatedParties = mapSlice(in.RelatedParties, relatedPartyToModel)
	full.Characteristics = mapSlice(in.Characteristics, characteristicToModel)
	full.ExternalReferences = mapSlice(in.ExternalReferences, externalReferenceToModel)
	full.TaxExemptions = mapSlice(in.TaxExemptions, taxExemptionToModel)
	full.Attachments = mapSlice(in.Attachments, attachmentToModel)
	assert.Equal(t, in, full.toDomain())
}

func TestChildMappers_GenerateMissingIDs(t *testing.T) {
	assert.NotEmpty(t, contactMediumToModel(domain.ContactMedium{}).ID)
	assert.NotEmpty(t, identificationToModel(domain.Identification{}).ID)
	assert.NotEmpty(t, relatedPartyToModel(domain.RelatedParty{}).ID)
	assert.NotEmpty(t, characteristicToModel(domain.PartyCharacteristic{}).ID)
	assert.NotEmpty(t, externalReferenceToModel(domain.ExternalReference{}).ID)
	assert.NotEmpty(t, taxExemptionToModel(domain.TaxExemption{}).ID)
	assert.NotEmpty(t, attachmentToModel(domain.Attachment{}).ID)
}

func TestAttachmentToModel_DropsContentData(t *testing.T) {
	m := attachmentToModel(domain.Attachment{ID: "a", ContentData: []byte("x")})
	assert.Nil(t, m.toDomain().ContentData)
}

func TestOutboxMapping_RoundTrip(t *testing.T) {
	now := time.Now()
	in := domain.OutboxEvent{
		ID: "o", RoutingKey: "k", Payload: []byte(`{}`), Headers: []byte(`{}`),
		Status: domain.StatusFailed, CreatedAt: now, ProcessedAt: &now,
	}
	assert.Equal(t, in, outboxToModel(in).toDomain())
}
