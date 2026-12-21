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
	tx := GetTx(ctx, r.db)
	if err := tx.Create(c).Error; err != nil {
		return fmt.Errorf("failed to create customer: %w", err)
	}
	return nil
}

func (r *CustomerRepository) GetCustomer(ctx context.Context, id string) (*domain.Customer, error) {
	var customer domain.Customer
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
		First(&customer, "id = ?", id).Error

	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, domain.ErrNotFound
		}
		return nil, fmt.Errorf("failed to get customer: %w", err)
	}

	return &customer, nil
}

func (r *CustomerRepository) PatchCustomer(ctx context.Context, id string, updates map[string]any) error {
	tx := GetTx(ctx, r.db)

	// Handle associations separately

	if privacy, ok := updates["privacy_consents"]; ok {
		if err := tx.Delete(&domain.PrivacyConsent{}, "customer_id = ?", id).Error; err != nil {
			return fmt.Errorf("failed to delete old privacy consents: %w", err)
		}
		if err := tx.Model(&domain.Customer{ID: id}).Association("PrivacyConsents").Replace(privacy); err != nil {
			return fmt.Errorf("failed to replace privacy consents: %w", err)
		}
		delete(updates, "privacy_consents")
	}
	if accounts, ok := updates["accounts"]; ok {
		if err := tx.Delete(&domain.CustomerAccount{}, "customer_id = ?", id).Error; err != nil {
			return fmt.Errorf("failed to delete old accounts: %w", err)
		}
		if err := tx.Model(&domain.Customer{ID: id}).Association("Accounts").Replace(accounts); err != nil {
			return fmt.Errorf("failed to replace accounts: %w", err)
		}
		delete(updates, "accounts")
	}
	if creditProfiles, ok := updates["credit_profiles"]; ok {
		if err := tx.Delete(&domain.CreditProfile{}, "customer_id = ?", id).Error; err != nil {
			return fmt.Errorf("failed to delete old credit profiles: %w", err)
		}
		if err := tx.Model(&domain.Customer{ID: id}).Association("CreditProfiles").Replace(creditProfiles); err != nil {
			return fmt.Errorf("failed to replace credit profiles: %w", err)
		}
		delete(updates, "credit_profiles")
	}
	if contacts, ok := updates["contact_mediums"]; ok {
		if err := tx.Delete(&domain.ContactMedium{}, "customer_id = ?", id).Error; err != nil {
			return fmt.Errorf("failed to delete old contact mediums: %w", err)
		}
		if err := tx.Model(&domain.Customer{ID: id}).Association("ContactMediums").Replace(contacts); err != nil {
			return fmt.Errorf("failed to replace contact mediums: %w", err)
		}
		delete(updates, "contact_mediums")
	}
	if chars, ok := updates["characteristics"]; ok {
		if err := tx.Delete(&domain.CustomerCharacteristic{}, "customer_id = ?", id).Error; err != nil {
			return fmt.Errorf("failed to delete old characteristics: %w", err)
		}
		if err := tx.Model(&domain.Customer{ID: id}).Association("Characteristics").Replace(chars); err != nil {
			return fmt.Errorf("failed to replace characteristics: %w", err)
		}
		delete(updates, "characteristics")
	}
	if related, ok := updates["related_parties"]; ok {
		if err := tx.Delete(&domain.RelatedParty{}, "customer_id = ?", id).Error; err != nil {
			return fmt.Errorf("failed to delete old related parties: %w", err)
		}
		if err := tx.Model(&domain.Customer{ID: id}).Association("RelatedParties").Replace(related); err != nil {
			return fmt.Errorf("failed to replace related parties: %w", err)
		}
		delete(updates, "related_parties")
	}
	if payments, ok := updates["payment_methods"]; ok {
		if err := tx.Delete(&domain.PaymentMethod{}, "customer_id = ?", id).Error; err != nil {
			return fmt.Errorf("failed to delete old payment methods: %w", err)
		}
		if err := tx.Model(&domain.Customer{ID: id}).Association("PaymentMethods").Replace(payments); err != nil {
			return fmt.Errorf("failed to replace payment methods: %w", err)
		}
		delete(updates, "payment_methods")
	}
	if segments, ok := updates["market_segments"]; ok {
		if err := tx.Delete(&domain.MarketSegment{}, "customer_id = ?", id).Error; err != nil {
			return fmt.Errorf("failed to delete old market segments: %w", err)
		}
		if err := tx.Model(&domain.Customer{ID: id}).Association("MarketSegments").Replace(segments); err != nil {
			return fmt.Errorf("failed to replace market segments: %w", err)
		}
		delete(updates, "market_segments")
	}

	// Update scalar fields if any remain
	if len(updates) > 0 {
		result := tx.Model(&domain.Customer{}).Where("id = ?", id).Updates(updates)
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
	tx := GetTx(ctx, r.db)
	result := tx.Delete(&domain.Customer{}, "id = ?", id)
	if result.Error != nil {
		return fmt.Errorf("failed to delete customer: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func (r *CustomerRepository) SearchCustomers(ctx context.Context, criteria map[string]any) ([]domain.Customer, error) {
	var customers []domain.Customer
	query := r.db.WithContext(ctx).Preload("Accounts")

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

	err := query.Find(&customers).Error
	return customers, err
}

func (r *CustomerRepository) AddInteraction(ctx context.Context, interaction *domain.CustomerInteraction) error {
	tx := GetTx(ctx, r.db)
	if err := tx.Create(interaction).Error; err != nil {
		return fmt.Errorf("failed to add interaction: %w", err)
	}
	return nil
}
