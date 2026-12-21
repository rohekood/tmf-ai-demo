package postgres

import (
	"tmf/services/party-management/internal/domain"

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
// stops compiling if either side drifts).

func contactMediumToModel(c domain.ContactMedium) contactMediumModel {
	m := contactMediumModel(c)
	m.ID = newIDIfEmpty(m.ID)
	return m
}

func (m contactMediumModel) toDomain() domain.ContactMedium { return domain.ContactMedium(m) }

func identificationToModel(i domain.Identification) identificationModel {
	m := identificationModel(i)
	m.ID = newIDIfEmpty(m.ID)
	return m
}

func (m identificationModel) toDomain() domain.Identification { return domain.Identification(m) }

func relatedPartyToModel(r domain.RelatedParty) relatedPartyModel {
	m := relatedPartyModel(r)
	m.ID = newIDIfEmpty(m.ID)
	return m
}

func (m relatedPartyModel) toDomain() domain.RelatedParty { return domain.RelatedParty(m) }

func characteristicToModel(c domain.PartyCharacteristic) partyCharacteristicModel {
	m := partyCharacteristicModel(c)
	m.ID = newIDIfEmpty(m.ID)
	return m
}

func (m partyCharacteristicModel) toDomain() domain.PartyCharacteristic {
	return domain.PartyCharacteristic(m)
}

func externalReferenceToModel(e domain.ExternalReference) externalReferenceModel {
	m := externalReferenceModel(e)
	m.ID = newIDIfEmpty(m.ID)
	return m
}

func (m externalReferenceModel) toDomain() domain.ExternalReference {
	return domain.ExternalReference(m)
}

func taxExemptionToModel(t domain.TaxExemption) taxExemptionModel {
	m := taxExemptionModel(t)
	m.ID = newIDIfEmpty(m.ID)
	return m
}

func (m taxExemptionModel) toDomain() domain.TaxExemption { return domain.TaxExemption(m) }

// attachmentToModel drops ContentData: the bytes live in attachment_contents, not on the row.
func attachmentToModel(a domain.Attachment) attachmentModel {
	return attachmentModel{
		ID: newIDIfEmpty(a.ID), OwnerID: a.OwnerID, Name: a.Name, MimeType: a.MimeType,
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
