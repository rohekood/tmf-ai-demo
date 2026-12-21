package postgres

import (
	"tmf/services/customer-management/internal/domain"

	"github.com/google/uuid"
)

// Mappers between domain entities and persistence models. Child rows get a generated id when the
// domain value has none (the behaviour the gorm BeforeCreate hooks used to provide).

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

func customerToModel(c domain.Customer) customerModel {
	return customerModel{
		ID: c.ID, Name: c.Name, Status: string(c.Status), StatusReason: c.StatusReason,
		ValidForStart: c.ValidForStart, ValidForEnd: c.ValidForEnd,
		PartyID: c.PartyID, PartyType: c.PartyType, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
		Accounts:             mapSlice(c.Accounts, accountToModel),
		CreditProfiles:       mapSlice(c.CreditProfiles, creditProfileToModel),
		ContactMediums:       mapSlice(c.ContactMediums, contactMediumToModel),
		Characteristics:      mapSlice(c.Characteristics, characteristicToModel),
		PrivacyConsents:      mapSlice(c.PrivacyConsents, privacyConsentToModel),
		RelatedParties:       mapSlice(c.RelatedParties, relatedPartyToModel),
		PaymentMethods:       mapSlice(c.PaymentMethods, paymentMethodToModel),
		MarketSegments:       mapSlice(c.MarketSegments, marketSegmentToModel),
		CustomerInteractions: mapSlice(c.CustomerInteractions, interactionToModel),
	}
}

func (m customerModel) toDomain() domain.Customer {
	return domain.Customer{
		ID: m.ID, Name: m.Name, Status: domain.CustomerStatus(m.Status), StatusReason: m.StatusReason,
		ValidForStart: m.ValidForStart, ValidForEnd: m.ValidForEnd,
		PartyID: m.PartyID, PartyType: m.PartyType, CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt,
		Accounts:             mapSlice(m.Accounts, customerAccountModel.toDomain),
		CreditProfiles:       mapSlice(m.CreditProfiles, creditProfileModel.toDomain),
		ContactMediums:       mapSlice(m.ContactMediums, contactMediumModel.toDomain),
		Characteristics:      mapSlice(m.Characteristics, customerCharacteristicModel.toDomain),
		PrivacyConsents:      mapSlice(m.PrivacyConsents, privacyConsentModel.toDomain),
		RelatedParties:       mapSlice(m.RelatedParties, relatedPartyModel.toDomain),
		PaymentMethods:       mapSlice(m.PaymentMethods, paymentMethodModel.toDomain),
		MarketSegments:       mapSlice(m.MarketSegments, marketSegmentModel.toDomain),
		CustomerInteractions: mapSlice(m.CustomerInteractions, customerInteractionModel.toDomain),
	}
}

// The child entities have the same fields as their models, so a struct conversion maps them (and
// stops compiling if either side drifts).

func accountToModel(a domain.CustomerAccount) customerAccountModel {
	m := customerAccountModel(a)
	m.ID = newIDIfEmpty(m.ID)
	return m
}

func (m customerAccountModel) toDomain() domain.CustomerAccount { return domain.CustomerAccount(m) }

func creditProfileToModel(c domain.CreditProfile) creditProfileModel {
	m := creditProfileModel(c)
	m.ID = newIDIfEmpty(m.ID)
	return m
}

func (m creditProfileModel) toDomain() domain.CreditProfile { return domain.CreditProfile(m) }

func contactMediumToModel(c domain.ContactMedium) contactMediumModel {
	m := contactMediumModel(c)
	m.ID = newIDIfEmpty(m.ID)
	return m
}

func (m contactMediumModel) toDomain() domain.ContactMedium { return domain.ContactMedium(m) }

func characteristicToModel(c domain.CustomerCharacteristic) customerCharacteristicModel {
	m := customerCharacteristicModel(c)
	m.ID = newIDIfEmpty(m.ID)
	return m
}

func (m customerCharacteristicModel) toDomain() domain.CustomerCharacteristic {
	return domain.CustomerCharacteristic(m)
}

func privacyConsentToModel(p domain.PrivacyConsent) privacyConsentModel {
	m := privacyConsentModel(p)
	m.ID = newIDIfEmpty(m.ID)
	return m
}

func (m privacyConsentModel) toDomain() domain.PrivacyConsent { return domain.PrivacyConsent(m) }

func relatedPartyToModel(r domain.RelatedParty) relatedPartyModel {
	m := relatedPartyModel(r)
	m.ID = newIDIfEmpty(m.ID)
	return m
}

func (m relatedPartyModel) toDomain() domain.RelatedParty { return domain.RelatedParty(m) }

func paymentMethodToModel(p domain.PaymentMethod) paymentMethodModel {
	m := paymentMethodModel(p)
	m.ID = newIDIfEmpty(m.ID)
	return m
}

func (m paymentMethodModel) toDomain() domain.PaymentMethod { return domain.PaymentMethod(m) }

func marketSegmentToModel(s domain.MarketSegment) marketSegmentModel {
	m := marketSegmentModel(s)
	m.ID = newIDIfEmpty(m.ID)
	return m
}

func (m marketSegmentModel) toDomain() domain.MarketSegment { return domain.MarketSegment(m) }

func interactionToModel(i domain.CustomerInteraction) customerInteractionModel {
	m := customerInteractionModel(i)
	m.ID = newIDIfEmpty(m.ID)
	return m
}

func (m customerInteractionModel) toDomain() domain.CustomerInteraction {
	return domain.CustomerInteraction(m)
}

func outboxEventToModel(e domain.OutboxEvent) outboxEventModel { return outboxEventModel(e) }

func (m outboxEventModel) toDomain() domain.OutboxEvent { return domain.OutboxEvent(m) }
