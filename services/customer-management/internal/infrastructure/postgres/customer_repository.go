package postgres

import (
	"context"
	"errors"
	"fmt"
	"tmf/services/customer-management/internal/domain"

	"gorm.io/gorm"
)

type CustomerRepository struct {
	db *gorm.DB
}

func NewCustomerRepository(db *gorm.DB) *CustomerRepository {
	return &CustomerRepository{db: db}
}

func (r *CustomerRepository) CreateCustomer(ctx context.Context, c *domain.Customer) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	m := customerToModel(*c)
	if err := tx.Create(&m).Error; err != nil {
		return fmt.Errorf("failed to create customer: %w", err)
	}
	// Hand back generated ids and timestamps, as the caller's value used to receive them.
	*c = m.toDomain()
	return nil
}

func (r *CustomerRepository) GetCustomer(ctx context.Context, id string) (*domain.Customer, error) {
	var m customerModel
	// GetTx isn't strictly necessary for reads but good for consistency if reading your own writes within tx
	err := GetTx(ctx, r.db).
		Preload("Accounts").
		Preload("CreditProfiles").
		Preload("ContactMediums").
		Preload("Characteristics").
		Preload("PrivacyConsents").
		Preload("RelatedParties").
		Preload("PaymentMethods").
		Preload("MarketSegments").
		Preload("CustomerInteractions").
		First(&m, "id = ?", id).Error

	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("failed to get customer: %w", err)
	}

	customer := m.toDomain()
	return &customer, nil
}

// replaceAssociation replaces all rows of one customer sub-resource with the domain values in v.
func replaceAssociation[D, M any](tx *gorm.DB, id string, v any, assoc, label string, toModel func(D) M) error {
	items, ok := v.([]D)
	if !ok {
		return fmt.Errorf("invalid %s update: unexpected type %T", label, v)
	}
	if err := tx.Delete(new(M), "customer_id = ?", id).Error; err != nil {
		return fmt.Errorf("failed to delete old %s: %w", label, err)
	}
	if err := tx.Model(&customerModel{ID: id}).Association(assoc).Replace(mapSlice(items, toModel)); err != nil {
		return fmt.Errorf("failed to replace %s: %w", label, err)
	}
	return nil
}

type associationPatch struct {
	key   string
	apply func(tx *gorm.DB, id string, v any) error
}

// associationPatches lists the PatchCustomer update keys handled as sub-resource replacements, in
// the order they are applied.
var associationPatches = []associationPatch{
	{"privacy_consents", func(tx *gorm.DB, id string, v any) error {
		return replaceAssociation(tx, id, v, "PrivacyConsents", "privacy consents", privacyConsentToModel)
	}},
	{"accounts", func(tx *gorm.DB, id string, v any) error {
		return replaceAssociation(tx, id, v, "Accounts", "accounts", accountToModel)
	}},
	{"credit_profiles", func(tx *gorm.DB, id string, v any) error {
		return replaceAssociation(tx, id, v, "CreditProfiles", "credit profiles", creditProfileToModel)
	}},
	{"contact_mediums", func(tx *gorm.DB, id string, v any) error {
		return replaceAssociation(tx, id, v, "ContactMediums", "contact mediums", contactMediumToModel)
	}},
	{"characteristics", func(tx *gorm.DB, id string, v any) error {
		return replaceAssociation(tx, id, v, "Characteristics", "characteristics", characteristicToModel)
	}},
	{"related_parties", func(tx *gorm.DB, id string, v any) error {
		return replaceAssociation(tx, id, v, "RelatedParties", "related parties", relatedPartyToModel)
	}},
	{"payment_methods", func(tx *gorm.DB, id string, v any) error {
		return replaceAssociation(tx, id, v, "PaymentMethods", "payment methods", paymentMethodToModel)
	}},
	{"market_segments", func(tx *gorm.DB, id string, v any) error {
		return replaceAssociation(tx, id, v, "MarketSegments", "market segments", marketSegmentToModel)
	}},
}

func (r *CustomerRepository) PatchCustomer(ctx context.Context, id string, updates map[string]any) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}

	// Handle associations separately
	for _, p := range associationPatches {
		if v, ok := updates[p.key]; ok {
			if err := p.apply(tx, id, v); err != nil {
				return err
			}
			delete(updates, p.key)
		}
	}

	// Update scalar fields if any remain
	if len(updates) > 0 {
		result := tx.Model(&customerModel{}).Where("id = ?", id).Updates(updates)
		if result.Error != nil {
			return fmt.Errorf("failed to patch customer: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return domain.ErrNotFound
		}
	}
	return nil
}

func (r *CustomerRepository) DeleteCustomer(ctx context.Context, id string) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	result := tx.Delete(&customerModel{}, "id = ?", id)
	if result.Error != nil {
		return fmt.Errorf("failed to delete customer: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func (r *CustomerRepository) SearchCustomers(ctx context.Context, criteria map[string]any) ([]domain.Customer, error) {
	var models []customerModel
	query := GetTx(ctx, r.db).Preload("Accounts")

	for key, value := range criteria {
		switch key {
		case "id":
			query = query.Where("id = ?", value)
		case "search":
			// Generic search across multiple fields
			searchTerm := "%" + value.(string) + "%"
			query = query.Where("(name ILIKE ? OR status ILIKE ? OR party_id = ? OR party_type ILIKE ?)",
				searchTerm, searchTerm, value, searchTerm)
		case "name":
			query = query.Where("name ILIKE ?", "%"+value.(string)+"%")
		case "status":
			query = query.Where("status = ?", value)
		case "party_id":
			query = query.Where("party_id = ?", value)
		default:
			return nil, fmt.Errorf("invalid search criteria: %s", key)
		}
	}

	err := query.Find(&models).Error
	return mapSlice(models, customerModel.toDomain), err
}

func (r *CustomerRepository) AddInteraction(ctx context.Context, interaction *domain.CustomerInteraction) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	m := interactionToModel(*interaction)
	if err := tx.Create(&m).Error; err != nil {
		return fmt.Errorf("failed to add interaction: %w", err)
	}
	*interaction = m.toDomain()
	return nil
}
