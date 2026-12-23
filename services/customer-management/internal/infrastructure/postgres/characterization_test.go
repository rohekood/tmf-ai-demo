package postgres

import (
	"context"
	"encoding/json"
	"sort"
	"testing"
	"time"
	"tmf/services/customer-management/internal/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// These tests pin the persistence behaviour of the customer repository (round trips on real
// postgres, the audit current user, the outbox rows and the JSON columns) so the domain/DAO
// split cannot change what is stored.

func fullCustomer() *domain.Customer {
	start := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	end := start.Add(24 * time.Hour)
	return &domain.Customer{
		ID: "char-1", Name: "Char", Status: domain.CustomerStatusActive, StatusReason: "because",
		ValidForStart: start, ValidForEnd: &end, PartyID: "party-char", PartyType: "Individual",
		Accounts:        []domain.CustomerAccount{{Name: "acc", AccountStatus: "Active", AccountType: "Billing", BillFormat: "Paper", BillingCycle: "Weekly"}},
		CreditProfiles:  []domain.CreditProfile{{CreditProfileDate: start, CreditRiskScore: 3, CreditScore: 700, ValidForStart: start, ValidForEnd: &end}},
		ContactMediums:  []domain.ContactMedium{{MediumType: "Email", Preferred: true, Value: "a@b.c", Street1: "s1", Street2: "s2", City: "c", StateOrProvince: "sp", Postcode: "pc", Country: "co", ValidForStart: start, ValidForEnd: &end}},
		Characteristics: []domain.CustomerCharacteristic{{Name: "seg", Value: "vip", ValueType: "string"}},
		PrivacyConsents: []domain.PrivacyConsent{{ConsentType: "Marketing", Status: "Given", ValidForStart: start, ValidForEnd: &end}},
		RelatedParties:  []domain.RelatedParty{{RelatedPartyID: "rp", Role: "Parent", Name: "P", ValidForStart: start, ValidForEnd: &end}},
		PaymentMethods:  []domain.PaymentMethod{{Type: "Card", Token: "tok-secret", Details: json.RawMessage(`{"last4": "4242", "n": 1}`), IsDefault: true, ValidForStart: start, ValidForEnd: &end}},
		MarketSegments:  []domain.MarketSegment{{Name: "Retail", Category: "B2C"}},
		CustomerInteractions: []domain.CustomerInteraction{
			{InteractionDate: start, Channel: "Web", Type: "Login", Description: "d", AgentID: "ag"},
		},
	}
}

func TestCharacterization_FullRoundTrip(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewCustomerRepository(db)
	ctx := context.Background()

	c := fullCustomer()
	require.NoError(t, repo.CreateCustomer(asTx(ctx, repo.db), c))

	// Create fills generated ids and timestamps on the caller's value.
	assert.False(t, c.CreatedAt.IsZero())
	assert.False(t, c.UpdatedAt.IsZero())
	assert.NotEmpty(t, c.Accounts[0].ID)
	assert.Equal(t, "char-1", c.Accounts[0].CustomerID)
	assert.NotEmpty(t, c.CreditProfiles[0].ID)
	assert.NotEmpty(t, c.ContactMediums[0].ID)
	assert.NotEmpty(t, c.Characteristics[0].ID)
	assert.NotEmpty(t, c.PrivacyConsents[0].ID)
	assert.NotEmpty(t, c.RelatedParties[0].ID)
	assert.NotEmpty(t, c.PaymentMethods[0].ID)
	assert.NotEmpty(t, c.MarketSegments[0].ID)
	assert.NotEmpty(t, c.CustomerInteractions[0].ID)
	assert.False(t, c.Accounts[0].CreatedAt.IsZero())

	got, err := repo.GetCustomer(ctx, "char-1")
	require.NoError(t, err)
	assert.Equal(t, "Char", got.Name)
	assert.Equal(t, "because", got.StatusReason)
	assert.Equal(t, domain.CustomerStatusActive, got.Status)
	assert.True(t, c.ValidForStart.Equal(got.ValidForStart))
	require.NotNil(t, got.ValidForEnd)
	assert.True(t, c.ValidForEnd.Equal(*got.ValidForEnd))
	assert.Equal(t, "party-char", got.PartyID)
	assert.Equal(t, "Individual", got.PartyType)

	require.Len(t, got.Accounts, 1)
	assert.Equal(t, c.Accounts[0].ID, got.Accounts[0].ID)
	assert.Equal(t, "Paper", got.Accounts[0].BillFormat)
	assert.Equal(t, "Weekly", got.Accounts[0].BillingCycle)
	assert.Equal(t, "Billing", got.Accounts[0].AccountType)
	require.Len(t, got.CreditProfiles, 1)
	assert.Equal(t, 3, got.CreditProfiles[0].CreditRiskScore)
	assert.Equal(t, 700, got.CreditProfiles[0].CreditScore)
	require.NotNil(t, got.CreditProfiles[0].ValidForEnd)
	require.Len(t, got.ContactMediums, 1)
	assert.Equal(t, "sp", got.ContactMediums[0].StateOrProvince)
	assert.True(t, got.ContactMediums[0].Preferred)
	require.Len(t, got.Characteristics, 1)
	assert.Equal(t, "string", got.Characteristics[0].ValueType)
	require.Len(t, got.PrivacyConsents, 1)
	assert.Equal(t, "Given", got.PrivacyConsents[0].Status)
	require.Len(t, got.RelatedParties, 1)
	assert.Equal(t, "rp", got.RelatedParties[0].RelatedPartyID)
	require.Len(t, got.MarketSegments, 1)
	assert.Equal(t, "B2C", got.MarketSegments[0].Category)
	require.Len(t, got.CustomerInteractions, 1)
	assert.Equal(t, "ag", got.CustomerInteractions[0].AgentID)

	// The token is persisted (never serialised to JSON); details is a jsonb column.
	require.Len(t, got.PaymentMethods, 1)
	pm := got.PaymentMethods[0]
	assert.Equal(t, "tok-secret", pm.Token)
	assert.True(t, pm.IsDefault)
	assert.JSONEq(t, `{"last4":"4242","n":1}`, string(pm.Details))
	raw, err := json.Marshal(pm)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "tok-secret")

	var row map[string]any
	require.NoError(t, db.Raw("SELECT token, details::text AS details FROM payment_methods WHERE id = ?", pm.ID).Scan(&row).Error)
	assert.Equal(t, "tok-secret", row["token"])
	assert.JSONEq(t, `{"last4":"4242","n":1}`, row["details"].(string))
}

func TestCharacterization_ZeroValuesRoundTrip(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewCustomerRepository(db)
	ctx := context.Background()

	c := &domain.Customer{ID: "char-zero", Status: domain.CustomerStatusActive, PartyID: "p", PaymentMethods: []domain.PaymentMethod{{ID: "pm-fixed", Type: "Card"}}}
	require.NoError(t, repo.CreateCustomer(asTx(ctx, repo.db), c))

	got, err := repo.GetCustomer(ctx, "char-zero")
	require.NoError(t, err)
	assert.Nil(t, got.ValidForEnd)
	assert.Empty(t, got.Accounts)
	require.Len(t, got.PaymentMethods, 1)
	assert.Equal(t, "pm-fixed", got.PaymentMethods[0].ID, "explicit ids are kept")
	assert.Nil(t, got.PaymentMethods[0].ValidForEnd)

	var nulls map[string]any
	require.NoError(t, db.Raw("SELECT details IS NULL AS details_null, valid_for_end IS NULL AS end_null FROM payment_methods WHERE id = 'pm-fixed'").Scan(&nulls).Error)
	t.Logf("zero-value payment method storage: %v, read back details=%q", nulls, string(got.PaymentMethods[0].Details))
	// A nil json.RawMessage is stored as SQL NULL and read back as nil.
	assert.Equal(t, true, nulls["details_null"])
	assert.Empty(t, got.PaymentMethods[0].Details)
}

func TestCharacterization_PatchReplacesAssociationsAndAudits(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewCustomerRepository(db)
	tm := NewTransactionManager(db)
	ctx := context.WithValue(context.Background(), domain.UserContextKey, "patch-user")

	require.NoError(t, repo.CreateCustomer(asTx(ctx, repo.db), fullCustomer()))

	err := tm.RunInTransaction(ctx, func(ctx context.Context) error {
		return repo.PatchCustomer(asTx(ctx, repo.db), "char-1", map[string]any{
			"name":     "Renamed",
			"party_id": "party-new",
			"status":   domain.CustomerStatusSuspended,
			"accounts": []domain.CustomerAccount{{Name: "only", AccountStatus: "Closed"}},
			"payment_methods": []domain.PaymentMethod{
				{Type: "Bank", Token: "t2", Details: json.RawMessage(`{"iban":"X"}`)},
			},
		})
	})
	require.NoError(t, err)

	got, err := repo.GetCustomer(context.Background(), "char-1")
	require.NoError(t, err)
	assert.Equal(t, "Renamed", got.Name)
	assert.Equal(t, "party-new", got.PartyID)
	assert.Equal(t, domain.CustomerStatusSuspended, got.Status)
	require.Len(t, got.Accounts, 1)
	assert.Equal(t, "only", got.Accounts[0].Name)
	assert.NotEmpty(t, got.Accounts[0].ID)
	assert.Equal(t, "char-1", got.Accounts[0].CustomerID)
	require.Len(t, got.PaymentMethods, 1)
	assert.Equal(t, "Bank", got.PaymentMethods[0].Type)
	assert.JSONEq(t, `{"iban":"X"}`, string(got.PaymentMethods[0].Details))
	// Untouched associations survive.
	assert.Len(t, got.CreditProfiles, 1)
	assert.Len(t, got.MarketSegments, 1)

	// The current user is recorded by the audit trigger on every table touched in the transaction.
	var users []string
	require.NoError(t, db.Raw("SELECT DISTINCT user_name FROM audit.logged_actions WHERE action IN ('U','D') AND (table_name IN ('customers','customer_accounts','payment_methods'))").Scan(&users).Error)
	assert.Equal(t, []string{"patch-user"}, users)
	var tables []string
	require.NoError(t, db.Raw("SELECT DISTINCT table_name FROM audit.logged_actions WHERE user_name = 'patch-user' AND action = 'U'").Scan(&tables).Error)
	assert.Equal(t, []string{"customers"}, tables)
}

func TestCharacterization_AddInteractionFillsValues(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewCustomerRepository(db)
	ctx := context.Background()
	require.NoError(t, repo.CreateCustomer(asTx(ctx, repo.db), &domain.Customer{ID: "char-i", Status: domain.CustomerStatusActive, PartyID: "p"}))

	i := &domain.CustomerInteraction{CustomerID: "char-i", InteractionDate: time.Now(), Channel: "Web", Type: "Call"}
	require.NoError(t, repo.AddInteraction(asTx(ctx, repo.db), i))
	assert.NotEmpty(t, i.ID)
	assert.False(t, i.CreatedAt.IsZero())

	got, err := repo.GetCustomer(ctx, "char-i")
	require.NoError(t, err)
	require.Len(t, got.CustomerInteractions, 1)
	assert.Equal(t, i.ID, got.CustomerInteractions[0].ID)
}

func TestCharacterization_SearchPreloadsAccountsOnly(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewCustomerRepository(db)
	ctx := context.Background()
	require.NoError(t, repo.CreateCustomer(asTx(ctx, repo.db), fullCustomer()))

	got, err := repo.SearchCustomers(ctx, map[string]any{"search": "Char"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Len(t, got[0].Accounts, 1)
	assert.Empty(t, got[0].CreditProfiles)
	assert.Empty(t, got[0].PaymentMethods)

	none, err := repo.SearchCustomers(ctx, map[string]any{"name": "nobody"})
	require.NoError(t, err)
	assert.Empty(t, none)
}

func TestCharacterization_OutboxRow(t *testing.T) {
	require.NotNil(t, sharedDB)
	require.NoError(t, sharedDB.Exec("TRUNCATE TABLE outbox_events").Error)
	pub := NewOutboxPublisher(NewOutboxRepository(sharedDB))
	ctx := context.WithValue(context.Background(), domain.UserContextKey, "outbox-user")

	require.NoError(t, pub.Publish(asTx(ctx, sharedDB), "customer.created", map[string]string{"id": "1"}))

	var row map[string]any
	require.NoError(t, sharedDB.Raw("SELECT id::text AS id, routing_key, payload::text AS payload, headers::text AS headers, status, created_at IS NOT NULL AS has_created, processed_at IS NULL AS unprocessed FROM outbox_events").Scan(&row).Error)
	assert.Len(t, row["id"], 36)
	assert.Equal(t, "customer.created", row["routing_key"])
	assert.JSONEq(t, `{"id":"1"}`, row["payload"].(string))
	assert.JSONEq(t, `{"user":"outbox-user"}`, row["headers"].(string))
	assert.Equal(t, "PENDING", row["status"])
	assert.Equal(t, true, row["has_created"])
	assert.Equal(t, true, row["unprocessed"])

	repo := NewOutboxRepository(sharedDB)
	pending, err := repo.FetchPending(context.Background(), 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, "customer.created", pending[0].RoutingKey)
	require.NoError(t, repo.MarkAsProcessed(context.Background(), pending[0].ID))
	require.NoError(t, sharedDB.Raw("SELECT status, processed_at IS NOT NULL AS processed FROM outbox_events").Scan(&row).Error)
	assert.Equal(t, "PUBLISHED", row["status"])
	assert.Equal(t, true, row["processed"])
}

// expectedColumns is the column set gorm resolved for each table before the domain/DAO split.
var expectedColumns = map[string][]string{
	"customers":                {"id", "name", "status", "status_reason", "valid_for_start", "valid_for_end", "party_id", "party_type", "created_at", "updated_at"},
	"customer_accounts":        {"id", "customer_id", "name", "account_status", "account_type", "created_at", "updated_at", "bill_format", "billing_cycle"},
	"credit_profiles":          {"id", "customer_id", "credit_profile_date", "credit_risk_score", "credit_score", "valid_for_start", "valid_for_end", "created_at", "updated_at"},
	"contact_mediums":          {"id", "customer_id", "medium_type", "preferred", "value", "street1", "street2", "city", "state_or_province", "postcode", "country", "valid_for_start", "valid_for_end", "created_at", "updated_at"},
	"customer_characteristics": {"id", "customer_id", "name", "value", "value_type", "created_at", "updated_at"},
	"privacy_consents":         {"id", "customer_id", "consent_type", "status", "valid_for_start", "valid_for_end", "created_at", "updated_at"},
	"related_parties":          {"id", "customer_id", "related_party_id", "role", "name", "valid_for_start", "valid_for_end", "created_at", "updated_at"},
	"payment_methods":          {"id", "customer_id", "type", "token", "details", "is_default", "valid_for_start", "valid_for_end", "created_at", "updated_at"},
	"market_segments":          {"id", "customer_id", "name", "category"},
	"customer_interactions":    {"id", "customer_id", "interaction_date", "channel", "type", "description", "agent_id", "created_at"},
	"outbox_events":            {"id", "routing_key", "payload", "headers", "status", "created_at", "processed_at"},
}

// gormColumns returns table name and column names gorm derives for a model.
func gormColumns(t *testing.T, db *gorm.DB, model any) (string, []string) {
	t.Helper()
	stmt := &gorm.Statement{DB: db}
	require.NoError(t, stmt.Parse(model))
	cols := make([]string, 0, len(stmt.Schema.DBNames))
	cols = append(cols, stmt.Schema.DBNames...)
	return stmt.Schema.Table, cols
}

// assertSchemaUnchanged checks the models map onto exactly the expected tables and columns, and
// that every column exists in the migrated database (the schema is owned by the SQL migrations).
func assertSchemaUnchanged(t *testing.T, models []any) {
	t.Helper()
	require.NotNil(t, sharedDB)
	seen := map[string]bool{}
	for _, m := range models {
		table, cols := gormColumns(t, sharedDB, m)
		seen[table] = true
		want, ok := expectedColumns[table]
		require.True(t, ok, "unexpected table %s", table)
		sort.Strings(cols)
		w := append([]string(nil), want...)
		sort.Strings(w)
		assert.Equal(t, w, cols, "columns of %s", table)

		var dbCols []string
		require.NoError(t, sharedDB.Raw("SELECT column_name FROM information_schema.columns WHERE table_schema = 'public' AND table_name = ?", table).Scan(&dbCols).Error)
		for _, c := range cols {
			assert.Contains(t, dbCols, c, "%s.%s missing in database", table, c)
		}
	}
	assert.Len(t, seen, len(expectedColumns))
}

// persistenceModels lists every gorm model the repositories use.
func persistenceModels() []any {
	return []any{&customerModel{}, &customerAccountModel{}, &creditProfileModel{}, &contactMediumModel{}, &customerCharacteristicModel{}, &privacyConsentModel{}, &relatedPartyModel{}, &paymentMethodModel{}, &marketSegmentModel{}, &customerInteractionModel{}, &outboxEventModel{}}
}

func TestCharacterization_SchemaUnchanged(t *testing.T) {
	assertSchemaUnchanged(t, persistenceModels())
}
