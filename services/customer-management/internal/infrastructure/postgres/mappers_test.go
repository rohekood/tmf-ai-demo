package postgres

import (
	"context"
	"encoding/json"
	"testing"
	"time"
	"tmf/services/customer-management/internal/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMappers_CustomerRoundTrip(t *testing.T) {
	c := *fullCustomer()
	for i := range c.Accounts {
		c.Accounts[i].ID = "a"
	}
	got := customerToModel(c).toDomain()
	assert.Equal(t, c.Accounts, got.Accounts)
	assert.Equal(t, c.PaymentMethods[0].Details, got.PaymentMethods[0].Details)
	assert.Equal(t, c.PaymentMethods[0].Token, got.PaymentMethods[0].Token)
	assert.NotEmpty(t, got.CreditProfiles[0].ID, "missing child ids are generated")
	assert.NotEmpty(t, got.CustomerInteractions[0].ID)

	c.ID = "x"
	m := customerToModel(c)
	assert.Equal(t, "Active", m.Status)
	assert.Equal(t, domain.CustomerStatusActive, m.toDomain().Status)
}

func TestMappers_PreserveNilSlicesAndIDs(t *testing.T) {
	m := customerToModel(domain.Customer{ID: "c"})
	assert.Nil(t, m.Accounts)
	assert.Nil(t, m.toDomain().PaymentMethods)

	ms := marketSegmentToModel(domain.MarketSegment{ID: "keep"})
	assert.Equal(t, "keep", ms.ID)
	assert.NotEqual(t, newIDIfEmpty(""), newIDIfEmpty(""))
}

func TestMappers_OutboxEventRoundTrip(t *testing.T) {
	now := time.Now()
	e := domain.OutboxEvent{ID: "i", RoutingKey: "k", Payload: json.RawMessage(`{}`), Headers: json.RawMessage(`{"a":"b"}`), Status: "PENDING", CreatedAt: now, ProcessedAt: &now}
	assert.Equal(t, e, outboxEventToModel(e).toDomain())
}

func TestPatchCustomer_RejectsWrongUpdateType(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewCustomerRepository(db)
	require.NoError(t, repo.CreateCustomer(asTx(context.Background(), repo.db), &domain.Customer{ID: "wt", Status: domain.CustomerStatusActive, PartyID: "p"}))

	err := repo.PatchCustomer(asTx(context.Background(), repo.db), "wt", map[string]any{"accounts": []string{"nope"}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid accounts update")
}
