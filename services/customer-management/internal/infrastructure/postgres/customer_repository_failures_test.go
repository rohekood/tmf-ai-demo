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
				err := repo.PatchCustomer(asTx(context.Background(), repo.db), "cust-x", map[string]any{tc.key: tc.payload})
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
	err := repo.PatchCustomer(asTx(context.Background(), repo.db), "cust-x", map[string]any{"name": "n"})
	require.ErrorIs(t, err, errInjected)
	assert.Contains(t, err.Error(), "failed to patch customer")
}

func TestGetCustomer_QueryFailure(t *testing.T) {
	repo := NewCustomerRepository(failingDB(t, "query", "customers"))
	_, err := repo.GetCustomer(context.Background(), "cust-x")
	require.ErrorIs(t, err, errInjected)
	assert.Contains(t, err.Error(), "failed to get customer")
}

func TestDeleteCustomer_DeleteFailure(t *testing.T) {
	repo := NewCustomerRepository(failingDB(t, "delete", "customers"))
	err := repo.DeleteCustomer(asTx(context.Background(), repo.db), "cust-x")
	require.ErrorIs(t, err, errInjected)
	assert.Contains(t, err.Error(), "failed to delete customer")
}

func TestSearchCustomers_Criteria(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewCustomerRepository(db)
	ctx := context.Background()
	require.NoError(t, repo.CreateCustomer(asTx(ctx, repo.db), &domain.Customer{ID: "s-1", Name: "Alpha", Status: domain.CustomerStatusActive, PartyID: "p-1"}))
	require.NoError(t, repo.CreateCustomer(asTx(ctx, repo.db), &domain.Customer{ID: "s-2", Name: "Beta", Status: domain.CustomerStatusActive, PartyID: "p-2"}))

	got, err := repo.SearchCustomers(ctx, map[string]any{"id": "s-1"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "Alpha", got[0].Name)

	_, err = repo.SearchCustomers(ctx, map[string]any{"bogus": "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid search criteria: bogus")
}
