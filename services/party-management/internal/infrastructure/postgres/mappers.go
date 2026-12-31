package postgres

import (
	"tmf/services/party-management/internal/domain"
	"tmf/services/party-management/internal/partyid"

	"github.com/google/uuid"
)

// Mappers between domain entities and persistence models.

// newIDIfEmpty returns id, or a fresh UUID when the domain value has none.
func newIDIfEmpty(id string) string {
	if id == "" {
		return uuid.New().String()
	}
	return id
}

// mapSlice converts a slice, preserving nil-ness.
func mapSlice[S, D any](in []S, f func(S) D) []D {
	if in == nil {
		return nil
	}
	out := make([]D, len(in))
	for i, v := range in {
		out[i] = f(v)
	}
	return out
}

// partyToModel maps the base party row only; the child collections are persisted separately by
// the repository (replace strategy), so they are deliberately left out.
func partyToModel(p domain.Party) partyModel {
	return partyModel{ID: p.ID, Type: string(p.Type), Href: p.Href, Status: p.Status, CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt}
}

func (m partyModel) toDomain() domain.Party {
	return domain.Party{
		ID: m.ID, Type: domain.PartyType(m.Type), Href: m.Href, Status: m.Status,
		CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt,
		ContactMediums:     mapSlice(m.ContactMediums, contactMediumModel.toDomain),
		Identifications:    mapSlice(m.Identifications, identificationModel.toDomain),
		RelatedParties:     mapSlice(m.RelatedParties, relatedPartyModel.toDomain),
		Characteristics:    mapSlice(m.Characteristics, partyCharacteristicModel.toDomain),
		ExternalReferences: mapSlice(m.ExternalReferences, externalReferenceModel.toDomain),
		TaxExemptions:      mapSlice(m.TaxExemptions, taxExemptionModel.toDomain),
		Attachments:        mapSlice(m.Attachments, attachmentModel.toDomain),
	}
}

// The child entities have the same fields as their models, so a struct conversion maps them (and
// stops compiling if either side drifts). The mappers keep ids as they are: the repository assigns
// missing ids on the domain value first (updateSubResources), so a write returns them to the caller.

func contactMediumToModel(c domain.ContactMedium) contactMediumModel { return contactMediumModel(c) }

func (m contactMediumModel) toDomain() domain.ContactMedium { return domain.ContactMedium(m) }

func identificationToModel(i domain.Identification) identificationModel {
	return identificationModel(i)
}

func (m identificationModel) toDomain() domain.Identification { return domain.Identification(m) }

// relatedPartyToModel stores the reference to the other party in its canonical form, the one the erase
// of that party matches (migration 000018 holds a trigger that does the same).
func relatedPartyToModel(r domain.RelatedParty) relatedPartyModel {
	m := relatedPartyModel(r)
	m.RelatedPartyID = partyid.Canonical(m.RelatedPartyID)
	return m
}

func (m relatedPartyModel) toDomain() domain.RelatedParty { return domain.RelatedParty(m) }

func characteristicToModel(c domain.PartyCharacteristic) partyCharacteristicModel {
	return partyCharacteristicModel(c)
}

func (m partyCharacteristicModel) toDomain() domain.PartyCharacteristic {
	return domain.PartyCharacteristic(m)
}

func externalReferenceToModel(e domain.ExternalReference) externalReferenceModel {
	return externalReferenceModel(e)
}

func (m externalReferenceModel) toDomain() domain.ExternalReference {
	return domain.ExternalReference(m)
}

func taxExemptionToModel(t domain.TaxExemption) taxExemptionModel { return taxExemptionModel(t) }

func (m taxExemptionModel) toDomain() domain.TaxExemption { return domain.TaxExemption(m) }

// attachmentToModel drops ContentData: the bytes live in attachment_contents, not on the row.
func attachmentToModel(a domain.Attachment) attachmentModel {
	return attachmentModel{
		ID: a.ID, OwnerID: a.OwnerID, Name: a.Name, MimeType: a.MimeType,
		AttachmentType: a.AttachmentType, RefType: a.RefType, RefID: a.RefID,
		CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt,
	}
}

func (m attachmentModel) toDomain() domain.Attachment {
	return domain.Attachment{
		ID: m.ID, OwnerID: m.OwnerID, Name: m.Name, MimeType: m.MimeType,
		AttachmentType: m.AttachmentType, RefType: m.RefType, RefID: m.RefID,
		CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt,
	}
}

func outboxToModel(e domain.OutboxEvent) outboxEventModel {
	return outboxEventModel{
		ID: e.ID, RoutingKey: e.RoutingKey, Payload: e.Payload, Headers: e.Headers,
		Status: string(e.Status), CreatedAt: e.CreatedAt, ProcessedAt: e.ProcessedAt,
	}
}

func (m outboxEventModel) toDomain() domain.OutboxEvent {
	return domain.OutboxEvent{
		ID: m.ID, RoutingKey: m.RoutingKey, Payload: m.Payload, Headers: m.Headers,
		Status: domain.OutboxEventStatus(m.Status), CreatedAt: m.CreatedAt, ProcessedAt: m.ProcessedAt,
	}
}
