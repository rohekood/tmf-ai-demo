package postgres

import (
	"context"
	"testing"
	"tmf/services/customer-management/internal/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// subResourceTables maps the PatchCustomer update key to its table and a non-empty payload.
var subResourceTables = []struct {
	key, table string
	payload    any
}{
	{"privacy_consents", "privacy_consents", []domain.PrivacyConsent{{ID: "p1"}}},
	{"accounts", "customer_accounts", []domain.CustomerAccount{{ID: "a1"}}},
	{"credit_profiles", "credit_profiles", []domain.CreditProfile{{ID: "c1"}}},
	{"contact_mediums", "contact_mediums", []domain.ContactMedium{{ID: "m1"}}},
	{"characteristics", "customer_characteristics", []domain.CustomerCharacteristic{{ID: "h1"}}},
	{"related_parties", "related_parties", []domain.RelatedParty{{ID: "r1"}}},
	{"payment_methods", "payment_methods", []domain.PaymentMethod{{ID: "y1"}}},
	{"market_segments", "market_segments", []domain.MarketSegment{{ID: "s1"}}},
}

func TestPatchCustomer_SubResourceFailures(t *testing.T) {
	for _, tc := range subResourceTables {
		for _, op := range []string{"delete", "create"} {
			t.Run(tc.key+"/"+op, func(t *testing.T) {
				repo := NewCustomerRepository(failingDB(t, op, tc.table))
				err := repo.PatchCustomer(context.Background(), "cust-x", map[string]any{tc.key: tc.payload})
				require.ErrorIs(t, err, errInjected)
				if op == "delete" {
					assert.Contains(t, err.Error(), "failed to delete old")
				} else {
					assert.Contains(t, err.Error(), "failed to replace")
				}
			})
		}
	}
}

func TestPatchCustomer_ScalarUpdateFailure(t *testing.T) {
	repo := NewCustomerRepository(failingDB(t, "update", "customers"))
	err := repo.PatchCustomer(context.Background(), "cust-x", map[string]any{"name": "n"})
	require.ErrorIs(t, err, errInjected)
	assert.Contains(t, err.Error(), "failed to patch customer")
}

func TestUpdateCustomer_SaveFailure(t *testing.T) {
	repo := NewCustomerRepository(failingDB(t, "update", "customers"))
	err := repo.UpdateCustomer(context.Background(), &domain.Customer{ID: "cust-x", Name: "n"})
	require.ErrorIs(t, err, errInjected)
	assert.Contains(t, err.Error(), "failed to update customer")
}

func TestUpdateCustomer_SubResourceFailures(t *testing.T) {
	cust := func() *domain.Customer {
		return &domain.Customer{
			ID: "cust-sub", Name: "n", Status: domain.CustomerStatusActive,
			Accounts:        []domain.CustomerAccount{{ID: "a1"}},
			CreditProfiles:  []domain.CreditProfile{{ID: "c1"}},
			ContactMediums:  []domain.ContactMedium{{ID: "m1"}},
			Characteristics: []domain.CustomerCharacteristic{{ID: "h1"}},
			PrivacyConsents: []domain.PrivacyConsent{{ID: "p1"}},
			RelatedParties:  []domain.RelatedParty{{ID: "r1"}},
			PaymentMethods:  []domain.PaymentMethod{{ID: "y1"}},
			MarketSegments:  []domain.MarketSegment{{ID: "s1"}},
		}
	}
	for _, tc := range subResourceTables {
		for _, op := range []string{"delete", "create"} {
			t.Run(tc.table+"/"+op, func(t *testing.T) {
				// Save upserts the nested rows first (one create per table), so the create
				// inside updateSubResources is the second matching statement.
				db := failingDB(t, op, tc.table, map[string]int{"delete": 0, "create": 1}[op])
				base := cust()
				require.NoError(t, NewCustomerRepository(sharedDB).CreateCustomer(context.Background(),
					&domain.Customer{ID: base.ID, Name: base.Name, Status: base.Status}))
				err := NewCustomerRepository(db).UpdateCustomer(context.Background(), base)
				require.ErrorIs(t, err, errInjected)
			})
		}
	}
}

func TestGetCustomer_QueryFailure(t *testing.T) {
	repo := NewCustomerRepository(failingDB(t, "query", "customers"))
	_, err := repo.GetCustomer(context.Background(), "cust-x")
	require.ErrorIs(t, err, errInjected)
	assert.Contains(t, err.Error(), "failed to get customer")
}

func TestDeleteCustomer_DeleteFailure(t *testing.T) {
	repo := NewCustomerRepository(failingDB(t, "delete", "customers"))
	err := repo.DeleteCustomer(context.Background(), "cust-x")
	require.ErrorIs(t, err, errInjected)
	assert.Contains(t, err.Error(), "failed to delete customer")
}

func TestSearchCustomers_Criteria(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewCustomerRepository(db)
	ctx := context.Background()
	require.NoError(t, repo.CreateCustomer(ctx, &domain.Customer{ID: "s-1", Name: "Alpha", Status: domain.CustomerStatusActive, PartyID: "p-1"}))
	require.NoError(t, repo.CreateCustomer(ctx, &domain.Customer{ID: "s-2", Name: "Beta", Status: domain.CustomerStatusActive, PartyID: "p-2"}))

	got, err := repo.SearchCustomers(ctx, map[string]any{"id": "s-1"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "Alpha", got[0].Name)

	_, err = repo.SearchCustomers(ctx, map[string]any{"bogus": "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid search criteria: bogus")
}
