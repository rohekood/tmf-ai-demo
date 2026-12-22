package postgres

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"tmf/services/party-management/internal/domain"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// errInjected is what an armed fault returns instead of running the statement.
var errInjected = errors.New("injected database failure")

// fault describes the one statement that must fail: a gorm operation on a table
// ("create", "update", "delete", "query") or, for op "raw", any raw statement
// containing sql; a "query" fault with sql set matches on the statement instead of the table
// (a raw query has none).
type fault struct {
	op    string
	table string
	sql   string
}

// faultDB is a gorm connection to the shared test database whose statements
// can be made to fail on demand. It exercises the repository's error paths for
// the failures a real database produces only by accident (a dropped connection,
// a deadlock, a full disk) without weakening any production code.
type faultDB struct {
	*gorm.DB
	mu    sync.Mutex
	armed *fault
}

func newFaultDB(t *testing.T) *faultDB {
	t.Helper()
	_, connStr := setupTestDB(t)
	db, err := gorm.Open(gormPostgres.Open(connStr), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	f := &faultDB{DB: db}
	hook := func(op string) func(*gorm.DB) {
		return func(tx *gorm.DB) {
			f.mu.Lock()
			armed := f.armed
			f.mu.Unlock()
			if armed == nil || armed.op != op {
				return
			}
			if op == "raw" {
				if strings.Contains(tx.Statement.SQL.String(), armed.sql) {
					_ = tx.AddError(errInjected)
				}
				return
			}
			if armed.sql != "" {
				if strings.Contains(tx.Statement.SQL.String(), armed.sql) {
					_ = tx.AddError(errInjected)
				}
				return
			}
			if tx.Statement.Table == armed.table {
				_ = tx.AddError(errInjected)
			}
		}
	}
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("fault:create", hook("create")))
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("fault:update", hook("update")))
	require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("fault:delete", hook("delete")))
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fault:query", hook("query")))
	// db.Raw(...).Scan runs the row callbacks, not the query ones.
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register("fault:row", hook("query")))
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("fault:raw", hook("raw")))
	return f
}

func (f *faultDB) arm(x fault) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.armed = &x
}

func (f *faultDB) disarm() { f.arm(fault{}) }

// fullParty returns a party with one row in every sub-resource table,
// including an attachment stored in attachment_contents.
func fullParty(id string, typ domain.PartyType) domain.Party {
	now := time.Now()
	return domain.Party{
		ID:     id,
		Type:   typ,
		Status: "Active",
		ContactMediums: []domain.ContactMedium{
			{ID: uuid.NewString(), MediumType: "email", Value: id + "@example.com", ValidForStart: now},
		},
		Identifications: []domain.Identification{
			{ID: uuid.NewString(), IdentificationType: "passport", IdentificationID: "P-" + id, IssuingDate: now, ValidForStart: now},
		},
		RelatedParties: []domain.RelatedParty{
			{ID: uuid.NewString(), RelatedPartyID: "other", RelatedPartyName: "Other", Role: "parent", ValidForStart: now},
		},
		Characteristics: []domain.PartyCharacteristic{
			{ID: uuid.NewString(), Name: "region", Value: "EU"},
		},
		ExternalReferences: []domain.ExternalReference{
			{ID: uuid.NewString(), ExternalSystemID: "crm", ExternalReferenceID: "X-" + id},
		},
		TaxExemptions: []domain.TaxExemption{
			{ID: uuid.NewString(), CertificateNumber: "C-" + id, IssuingJurisdiction: "DE", ValidForStart: now},
		},
		Attachments: []domain.Attachment{
			{ID: uuid.NewString(), Name: "a.txt", MimeType: "text/plain", ContentData: []byte("payload")},
		},
	}
}

func newInd(id string) *domain.Individual {
	return &domain.Individual{Party: fullParty(id, domain.PartyTypeIndividual), GivenName: "Given", FamilyName: "Family"}
}

func newOrg(id string) *domain.Organization {
	return &domain.Organization{Party: fullParty(id, domain.PartyTypeOrganization), TradingName: "Trading"}
}

// subResourceFaults lists every statement updateSubResources runs: the delete
// of the previous rows and the insert of the new ones, per sub-resource table.
func subResourceFaults() map[string]fault {
	faults := map[string]fault{
		"attachment content insert": {op: "create", table: "attachment_contents"},
		"attachment content lookup": {op: "query", table: "attachment_contents"},
		"attachment content delete": {op: "delete", table: "attachment_contents"},
		"foreign id lookup":         {op: "query", sql: "UNION SELECT id FROM attachment_contents"},
	}
	for _, table := range []string{
		"party_contact_mediums", "identifications", "related_parties", "party_characteristics",
		"external_references", "party_tax_exemptions", "party_attachments",
	} {
		faults[table+" delete"] = fault{op: "delete", table: table}
		faults[table+" insert"] = fault{op: "create", table: table}
		if table != "party_attachments" {
			faults[table+" foreign id lookup"] = fault{op: "query", table: table}
		}
	}
	return faults
}

func mergeFaults(maps ...map[string]fault) map[string]fault {
	out := map[string]fault{}
	for _, m := range maps {
		for k, v := range m {
			out[k] = v
		}
	}
	return out
}

// assertRollback checks that a failed write left nothing behind.
func assertNoParty(t *testing.T, db *gorm.DB, id string) {
	t.Helper()
	var n int64
	require.NoError(t, db.Table("parties").Where("id = ?", id).Count(&n).Error)
	assert.Zero(t, n, "a failed write must roll back the party row")
}

func TestPartyRepository_CreateFailures(t *testing.T) {
	db, _ := setupTestDB(t)
	f := newFaultDB(t)
	repo := NewPartyRepository(f.DB)
	ctx := context.Background()

	t.Run("individual", func(t *testing.T) {
		faults := mergeFaults(subResourceFaults(), map[string]fault{
			"set_config":         {op: "raw", sql: "set_config"},
			"parties insert":     {op: "create", table: "parties"},
			"individuals insert": {op: "create", table: "individuals"},
		})
		for name, x := range faults {
			t.Run(name, func(t *testing.T) {
				defer f.disarm()
				ind := newInd("flt-" + uuid.NewString())
				f.arm(x)

				err := repo.CreateIndividual(ctx, ind)

				require.ErrorIs(t, err, errInjected)
				assertNoParty(t, db, ind.ID)
			})
		}
	})

	t.Run("organization", func(t *testing.T) {
		faults := mergeFaults(subResourceFaults(), map[string]fault{
			"set_config":           {op: "raw", sql: "set_config"},
			"parties insert":       {op: "create", table: "parties"},
			"organizations insert": {op: "create", table: "organizations"},
		})
		for name, x := range faults {
			t.Run(name, func(t *testing.T) {
				defer f.disarm()
				org := newOrg("flt-" + uuid.NewString())
				f.arm(x)

				err := repo.CreateOrganization(ctx, org)

				require.ErrorIs(t, err, errInjected)
				assertNoParty(t, db, org.ID)
			})
		}
	})
}

func TestPartyRepository_UpdateFailures(t *testing.T) {
	db, _ := setupTestDB(t)
	f := newFaultDB(t)
	plain := NewPartyRepository(db)
	repo := NewPartyRepository(f.DB)
	ctx := context.Background()

	// seedInd / seedOrg create the party the update will touch, through the
	// healthy connection.
	seedInd := func(t *testing.T) *domain.Individual {
		ind := newInd("flt-" + uuid.NewString())
		require.NoError(t, plain.CreateIndividual(ctx, ind))
		return ind
	}
	seedOrg := func(t *testing.T) *domain.Organization {
		org := newOrg("flt-" + uuid.NewString())
		require.NoError(t, plain.CreateOrganization(ctx, org))
		return org
	}

	t.Run("individual", func(t *testing.T) {
		faults := mergeFaults(subResourceFaults(), map[string]fault{
			"set_config":         {op: "raw", sql: "set_config"},
			"parties update":     {op: "update", table: "parties"},
			"individuals update": {op: "update", table: "individuals"},
		})
		for name, x := range faults {
			t.Run(name, func(t *testing.T) {
				defer f.disarm()
				ind := seedInd(t)
				ind.GivenName = "Changed"
				f.arm(x)

				require.ErrorIs(t, repo.UpdateIndividual(ctx, ind), errInjected)

				got, err := plain.GetIndividual(ctx, ind.ID)
				require.NoError(t, err)
				assert.Equal(t, "Given", got.GivenName, "a failed update must roll back")
			})
		}
	})

	// A party stored as an organization that is updated as an individual is
	// migrated: the individual row is created and the organization row removed.
	t.Run("organization migrated to individual", func(t *testing.T) {
		for name, x := range map[string]fault{
			"individuals insert":   {op: "create", table: "individuals"},
			"organizations delete": {op: "delete", table: "organizations"},
		} {
			t.Run(name, func(t *testing.T) {
				defer f.disarm()
				org := seedOrg(t)
				migrated := &domain.Individual{Party: org.Party, GivenName: "Now", FamilyName: "Person"}
				migrated.Type = domain.PartyTypeIndividual
				f.arm(x)

				require.ErrorIs(t, repo.UpdateIndividual(ctx, migrated), errInjected)

				got, err := plain.GetOrganization(ctx, org.ID)
				require.NoError(t, err, "the organization is still intact")
				assert.Equal(t, "Trading", got.TradingName)
			})
		}
	})

	t.Run("organization", func(t *testing.T) {
		faults := mergeFaults(subResourceFaults(), map[string]fault{
			"set_config":           {op: "raw", sql: "set_config"},
			"parties update":       {op: "update", table: "parties"},
			"organizations update": {op: "update", table: "organizations"},
		})
		for name, x := range faults {
			t.Run(name, func(t *testing.T) {
				defer f.disarm()
				org := seedOrg(t)
				org.TradingName = "Changed"
				f.arm(x)

				require.ErrorIs(t, repo.UpdateOrganization(ctx, org), errInjected)

				got, err := plain.GetOrganization(ctx, org.ID)
				require.NoError(t, err)
				assert.Equal(t, "Trading", got.TradingName, "a failed update must roll back")
			})
		}
	})

	t.Run("individual migrated to organization", func(t *testing.T) {
		for name, x := range map[string]fault{
			"organizations insert": {op: "create", table: "organizations"},
			"individuals delete":   {op: "delete", table: "individuals"},
		} {
			t.Run(name, func(t *testing.T) {
				defer f.disarm()
				ind := seedInd(t)
				migrated := &domain.Organization{Party: ind.Party, TradingName: "Now Corp"}
				migrated.Type = domain.PartyTypeOrganization
				f.arm(x)

				require.ErrorIs(t, repo.UpdateOrganization(ctx, migrated), errInjected)

				got, err := plain.GetIndividual(ctx, ind.ID)
				require.NoError(t, err, "the individual is still intact")
				assert.Equal(t, "Given", got.GivenName)
			})
		}
	})
}

func TestPartyRepository_DeleteFailures(t *testing.T) {
	db, _ := setupTestDB(t)
	f := newFaultDB(t)
	plain := NewPartyRepository(db)
	repo := NewPartyRepository(f.DB)
	ctx := context.Background()

	tests := []struct {
		name  string
		typ   domain.PartyType
		fault fault
	}{
		{"party lookup", domain.PartyTypeIndividual, fault{op: "query", table: "parties"}},
		{"individual row", domain.PartyTypeIndividual, fault{op: "delete", table: "individuals"}},
		{"organization row", domain.PartyTypeOrganization, fault{op: "delete", table: "organizations"}},
		{"party row of an individual", domain.PartyTypeIndividual, fault{op: "delete", table: "parties"}},
		{"party row of an organization", domain.PartyTypeOrganization, fault{op: "delete", table: "parties"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer f.disarm()
			id := "flt-" + uuid.NewString()
			if tt.typ == domain.PartyTypeIndividual {
				require.NoError(t, plain.CreateIndividual(ctx, newInd(id)))
			} else {
				require.NoError(t, plain.CreateOrganization(ctx, newOrg(id)))
			}
			f.arm(tt.fault)

			err := repo.DeleteParty(ctx, id)

			require.ErrorIs(t, err, errInjected)
			assert.NotErrorIs(t, err, domain.ErrNotFound)
			_, getErr := plain.GetParty(ctx, id)
			assert.NoError(t, getErr, "a failed delete must roll back")
		})
	}
}

func TestPartyRepository_ReadFailures(t *testing.T) {
	db, _ := setupTestDB(t)
	f := newFaultDB(t)
	plain := NewPartyRepository(db)
	repo := NewPartyRepository(f.DB)
	ctx := context.Background()

	indID, orgID := "flt-"+uuid.NewString(), "flt-"+uuid.NewString()
	require.NoError(t, plain.CreateIndividual(ctx, newInd(indID)))
	require.NoError(t, plain.CreateOrganization(ctx, newOrg(orgID)))

	for _, table := range []string{"parties", "individuals", "party_contact_mediums"} {
		t.Run("individual/"+table, func(t *testing.T) {
			defer f.disarm()
			f.arm(fault{op: "query", table: table})

			got, err := repo.GetIndividual(ctx, indID)

			require.ErrorIs(t, err, errInjected)
			assert.Nil(t, got)
		})
	}
	for _, table := range []string{"parties", "organizations", "party_contact_mediums"} {
		t.Run("organization/"+table, func(t *testing.T) {
			defer f.disarm()
			f.arm(fault{op: "query", table: table})

			got, err := repo.GetOrganization(ctx, orgID)

			require.ErrorIs(t, err, errInjected)
			assert.Nil(t, got)
		})
	}

	// Attachment bytes are best effort: when they cannot be read the party is
	// still returned, just without the content.
	t.Run("attachment content read failure is tolerated", func(t *testing.T) {
		defer f.disarm()
		f.arm(fault{op: "query", table: "attachment_contents"})

		got, err := repo.GetIndividual(ctx, indID)

		require.NoError(t, err)
		require.Len(t, got.Attachments, 1)
		assert.Equal(t, "Internal", got.Attachments[0].RefType)
		assert.Empty(t, got.Attachments[0].ContentData)
	})
}

// When the event was published but marking it processed fails, the event stays
// pending (so it is retried) and the worker keeps running.
func TestOutboxWorker_ProcessEvent_MarkProcessedFailure(t *testing.T) {
	db, _ := setupTestDB(t)
	f := newFaultDB(t)
	plain := NewOutboxRepository(db)
	ctx := context.Background()

	event := &domain.OutboxEvent{
		ID: uuid.NewString(), RoutingKey: "evt.mark-fail", Payload: []byte(`{"a":1}`), Status: domain.StatusPending,
	}
	require.NoError(t, plain.Save(ctx, event))

	published := 0
	pub := &mockRabbitPublisher{publishFn: func(context.Context, string, string, any) error {
		published++
		return nil
	}}
	f.arm(fault{op: "update", table: "outbox_events"})

	NewOutboxWorker(NewOutboxRepository(f.DB), pub).processBatch(ctx)

	assert.GreaterOrEqual(t, published, 1)
	var stored outboxEventModel
	require.NoError(t, db.First(&stored, "id = ?", event.ID).Error)
	assert.Equal(t, string(domain.StatusPending), stored.Status)
}

func TestSearchParties_ByStatus(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db)
	ctx := context.Background()
	status := "Status-" + uuid.NewString()
	active := newInd("srch-" + uuid.NewString())
	active.Status = status
	other := newInd("srch-" + uuid.NewString())
	require.NoError(t, repo.CreateIndividual(ctx, active))
	require.NoError(t, repo.CreateIndividual(ctx, other))

	got, err := repo.SearchParties(ctx, map[string]any{"status": status})

	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, active.ID, got[0].ID)
}

// is_legal_entity alone must join the organizations table itself.
func TestSearchParties_IsLegalEntityWithoutOtherOrganizationCriteria(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db)
	ctx := context.Background()
	org := newOrg("srch-" + uuid.NewString())
	org.IsLegalEntity = true
	org.Status = "LE-" + uuid.NewString()
	require.NoError(t, repo.CreateOrganization(ctx, org))

	got, err := repo.SearchParties(ctx, map[string]any{"is_legal_entity": true, "status": org.Status})

	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, org.ID, got[0].ID)

	got, err = repo.SearchParties(ctx, map[string]any{"is_legal_entity": false, "status": org.Status})
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestOutboxRepository_SaveFailure(t *testing.T) {
	f := newFaultDB(t)
	f.arm(fault{op: "create", table: "outbox_events"})

	ev := &domain.OutboxEvent{ID: uuid.NewString(), RoutingKey: "evt.fail", Payload: []byte(`{}`), Status: domain.StatusPending}
	require.ErrorIs(t, NewOutboxRepository(f.DB).Save(context.Background(), ev), errInjected)
	assert.True(t, ev.CreatedAt.IsZero(), "a failed save leaves the event untouched")
}
