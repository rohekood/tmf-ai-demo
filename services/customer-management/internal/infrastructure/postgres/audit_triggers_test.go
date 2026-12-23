package postgres

import (
	"context"
	"testing"
	"time"
	"tmf/services/customer-management/internal/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// auditedChildTables are the customer sub-resource tables created after the first audit migration
// (000003); each must be audited with the user who made the change.
var auditedChildTables = []string{
	"customer_characteristics",
	"privacy_consents",
	"related_parties",
	"payment_methods",
	"market_segments",
	"customer_interactions",
}

// patchKeys maps a child table to the PatchCustomer key that replaces its rows. Interactions have
// no patch key: they are removed by the delete cascade.
var patchKeys = map[string]struct {
	key   string
	empty any
}{
	"customer_characteristics": {"characteristics", []domain.CustomerCharacteristic{}},
	"privacy_consents":         {"privacy_consents", []domain.PrivacyConsent{}},
	"related_parties":          {"related_parties", []domain.RelatedParty{}},
	"payment_methods":          {"payment_methods", []domain.PaymentMethod{}},
	"market_segments":          {"market_segments", []domain.MarketSegment{}},
}

func auditUsers(t *testing.T, db *gorm.DB, table, action string) []string {
	t.Helper()
	var users []string
	require.NoError(t, db.Raw("SELECT user_name FROM audit.logged_actions WHERE table_name = ? AND action = ?", table, action).Scan(&users).Error)
	return users
}

func TestAuditTriggers_ChildTablesRecordTheContextUser(t *testing.T) {
	for _, table := range auditedChildTables {
		t.Run(table, func(t *testing.T) {
			db, _ := setupTestDB(t)
			repo := NewCustomerRepository(db)
			tm := NewTransactionManager(db)
			user := "audit-user-" + table
			ctx := context.WithValue(context.Background(), domain.UserContextKey, user)

			// Insert through the repository.
			c := fullCustomer()
			require.NoError(t, tm.RunInTransaction(ctx, func(ctx context.Context) error {
				if err := repo.CreateCustomer(asTx(ctx, repo.db), c); err != nil {
					return err
				}
				return repo.AddInteraction(asTx(ctx, repo.db), &domain.CustomerInteraction{
					CustomerID: c.ID, InteractionDate: time.Now(), Channel: "Web", Type: "Call",
				})
			}))
			assert.Equal(t, []string{user}, distinct(auditUsers(t, db, table, "I")), "insert")

			// Update (the repository replaces sub-resources, so update the row directly in a
			// transaction that carries the user).
			require.NoError(t, tm.RunInTransaction(ctx, func(ctx context.Context) error {
				return GetTx(ctx, db).Exec("UPDATE "+table+" SET customer_id = customer_id WHERE customer_id = ?", c.ID).Error
			}))
			assert.Equal(t, []string{user}, distinct(auditUsers(t, db, table, "U")), "update")

			// Delete through the repository: a patch replacement, or the cascade of a customer delete.
			require.NoError(t, tm.RunInTransaction(ctx, func(ctx context.Context) error {
				if p, ok := patchKeys[table]; ok {
					return repo.PatchCustomer(asTx(ctx, repo.db), c.ID, map[string]any{p.key: p.empty})
				}
				return repo.DeleteCustomer(asTx(ctx, repo.db), c.ID)
			}))
			assert.Equal(t, []string{user}, distinct(auditUsers(t, db, table, "D")), "delete")
		})
	}
}

func distinct(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// auditExcluded lists the tables that deliberately have no audit trigger, with the reason.
var auditExcluded = map[string]string{
	// POSTGRES_STANDARDS.md section 5: all public tables except outbox_events usually. The outbox
	// is a high-churn transient queue (insert, publish update, cleanup delete) whose content
	// duplicates the audited aggregate change; qualification, shopping-cart and pocv skip it too.
	"outbox_events": "transient outbox queue, excluded by the Postgres standard",
}

func TestAuditTriggers_EveryTableIsAudited(t *testing.T) {
	db, _ := setupTestDB(t)

	var tables []string
	require.NoError(t, db.Raw(`SELECT table_name FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE' ORDER BY table_name`).Scan(&tables).Error)
	require.NotEmpty(t, tables)

	var audited []string
	require.NoError(t, db.Raw(`SELECT DISTINCT event_object_table FROM information_schema.triggers
		WHERE trigger_schema = 'public' AND trigger_name = 'audit_trigger'
		GROUP BY event_object_table
		HAVING array_agg(event_manipulation::text ORDER BY event_manipulation::text) @> ARRAY['DELETE','INSERT','UPDATE']`).Scan(&audited).Error)
	have := map[string]bool{}
	for _, a := range audited {
		have[a] = true
	}

	for _, table := range tables {
		if reason, ok := auditExcluded[table]; ok {
			assert.False(t, have[table], "%s is excluded (%s) but has an audit trigger", table, reason)
			continue
		}
		assert.True(t, have[table], "table %s has no audit_trigger for INSERT, UPDATE and DELETE", table)
	}
	for table := range auditExcluded {
		assert.Contains(t, tables, table, "stale exclusion: %s no longer exists", table)
	}
}
