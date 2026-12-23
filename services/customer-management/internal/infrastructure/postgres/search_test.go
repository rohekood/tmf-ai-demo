package postgres

import (
	"context"
	"testing"
	"tmf/services/customer-management/internal/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSearchCustomers_Generic(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewCustomerRepository(db)
	ctx := context.Background()

	cust1 := &domain.Customer{ID: "gen-1", Name: "John Doe", Status: domain.CustomerStatusActive, PartyID: "p-1", PartyType: "Individual"}
	cust2 := &domain.Customer{ID: "gen-2", Name: "Jane Smith", Status: domain.CustomerStatusSuspended, PartyID: "p-2", PartyType: "Organization"}
	require.NoError(t, repo.CreateCustomer(asTx(ctx, repo.db), cust1))
	require.NoError(t, repo.CreateCustomer(asTx(ctx, repo.db), cust2))

	// Search Generic "John" (Name)
	results, err := repo.SearchCustomers(ctx, map[string]any{"search": "John"})
	assert.NoError(t, err)
	assert.Len(t, results, 1)
	assert.Equal(t, "gen-1", results[0].ID)

	// Search Generic "Active" (Status)
	results, err = repo.SearchCustomers(ctx, map[string]any{"search": "Active"})
	assert.NoError(t, err)
	assert.Len(t, results, 1)
	assert.Equal(t, "gen-1", results[0].ID)

	// Search Generic "p-2" (PartyID)
	results, err = repo.SearchCustomers(ctx, map[string]any{"search": "p-2"})
	assert.NoError(t, err)
	assert.Len(t, results, 1)
	assert.Equal(t, "gen-2", results[0].ID)

	// Search Generic "Organization" (PartyType)
	results, err = repo.SearchCustomers(ctx, map[string]any{"search": "Organization"})
	assert.NoError(t, err)
	assert.Len(t, results, 1)
	assert.Equal(t, "gen-2", results[0].ID)
}

func TestSearchCustomers_WithAccounts(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewCustomerRepository(db)
	ctx := context.Background()

	cust := &domain.Customer{
		ID:        "cust-acc-1",
		Name:      "Customer With Account",
		Status:    domain.CustomerStatusActive,
		PartyID:   "p-acc-1",
		PartyType: "Individual",
		Accounts: []domain.CustomerAccount{
			{ID: "acc-1", Name: "Main Account", AccountStatus: "active", AccountType: "postpaid"},
		},
	}
	require.NoError(t, repo.CreateCustomer(asTx(ctx, repo.db), cust))

	// Search and verify accounts are loaded
	results, err := repo.SearchCustomers(ctx, map[string]any{"name": "Customer With Account"})
	assert.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, "cust-acc-1", results[0].ID)
	// This assertion fails if Preload("Accounts") is missing
	assert.Len(t, results[0].Accounts, 1)
	assert.Equal(t, "acc-1", results[0].Accounts[0].ID)
}

// SearchCustomers uses the context transaction like every other repository method, so a search
// inside RunInTransaction sees that transaction's uncommitted writes (a second pooled connection
// would not) and a search outside it does not.
func TestSearchCustomers_SeesUncommittedWritesInTransaction(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewCustomerRepository(db)
	tm := NewTransactionManager(db)
	ctx := context.WithValue(context.Background(), domain.UserContextKey, "search-tx-user")

	err := tm.RunInTransaction(ctx, func(txCtx context.Context) error {
		require.NoError(t, repo.CreateCustomer(asTx(txCtx, repo.db), &domain.Customer{
			ID: "search-tx-1", Name: "Uncommitted", Status: domain.CustomerStatusActive, PartyID: "p-tx", PartyType: "Individual",
		}))

		inside, err := repo.SearchCustomers(txCtx, map[string]any{"party_id": "p-tx"})
		require.NoError(t, err)
		require.Len(t, inside, 1, "search inside the transaction sees its own uncommitted insert")
		assert.Equal(t, "search-tx-1", inside[0].ID)

		outside, err := repo.SearchCustomers(ctx, map[string]any{"party_id": "p-tx"})
		require.NoError(t, err)
		assert.Empty(t, outside, "a search outside the transaction does not see it")
		return nil
	})
	require.NoError(t, err)
}
