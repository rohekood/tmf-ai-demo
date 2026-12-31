package postgres

import (
	"context"
	"testing"

	"tmf/pkg/audituser"
	"tmf/pkg/writeguard"
	"tmf/services/party-management/internal/domain"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// GAP-016 follow-up. Party differs from the other services: its repository does not take the
// audit user from the transaction manager, every write method sets it itself (withUser: a
// set_config on the very transaction that writes, the context's own or one it opens), and
// TransactionManager.Run sets none. So a write on a bare context is neither refused nor audited
// as the database login: withUser attributes it to the context's user, or to "unknown" when the
// message carries none. What must hold is that no write bypasses withUser; two guards pin it: a
// runtime one (every write method, on a bare and on a user context, audits that user and never
// the database login) and a source scan (no write is issued on a handle from GetTx or on a db
// field; the writes in party_repository.go use the tx parameter withUser hands them).

func TestWrites_AreAuditedWithTheContextUserNeverTheDatabaseLogin(t *testing.T) {
	db, _ := setupTestDB(t)
	repo := NewPartyRepository(db, testKeys, testOutboxRetention)
	login := func() (v string) {
		require.NoError(t, db.Raw(`SELECT session_user`).Scan(&v).Error)
		return v
	}()

	write := func(ctx context.Context, name, id string) error {
		ind := richIndividual(id)
		o := &domain.Organization{
			Party:       domain.Party{ID: id, Type: domain.PartyTypeOrganization, Status: "Active"},
			TradingName: "Acme",
		}
		switch name {
		case "create individual":
			return repo.CreateIndividual(ctx, ind)
		case "create organization":
			return repo.CreateOrganization(ctx, o)
		case "update individual":
			ind.FamilyName = "Changed"
			return repo.UpdateIndividual(ctx, ind)
		case "update organization":
			o.TradingName = "Changed"
			return repo.UpdateOrganization(ctx, o)
		default:
			return repo.DeleteParty(ctx, id)
		}
	}
	steps := []struct {
		name string
		pre  string // step that creates the party this one acts on, "" for none
	}{
		{"create individual", ""},
		{"create organization", ""},
		{"update individual", "create individual"},
		{"update organization", "create organization"},
		{"delete party", "create individual"},
	}

	for _, user := range []string{"", "alice"} {
		ctx := context.Background()
		want := "unknown"
		if user != "" {
			ctx, want = context.WithValue(ctx, domain.UserContextKey, user), user
		}
		for _, s := range steps {
			t.Run(s.name+"/"+want, func(t *testing.T) {
				// The erase is the system's, never the user's of the command (PERSONAL_DATA.md 4.8).
				want := want
				if s.name == "delete party" {
					want = audituser.SystemUser(serviceName)
				}
				resetAuditLog(t, db)
				id := "wg-" + uuid.NewString()
				if s.pre != "" {
					require.NoError(t, write(ctx, s.pre, id))
					resetAuditLog(t, db)
				}
				require.NoError(t, write(ctx, s.name, id))

				var users []string
				require.NoError(t, db.Raw(`SELECT DISTINCT user_name FROM audit.logged_actions`).Scan(&users).Error)
				assert.Equal(t, []string{want}, users)
				assert.NotContains(t, users, login)
			})
		}
	}
}

func resetAuditLog(t *testing.T, db *gorm.DB) {
	t.Helper()
	require.NoError(t, db.Exec(`TRUNCATE audit.logged_actions`).Error)
}

var writeGuardConfig = writeguard.Config{
	WriteMethods:      []string{"Create", "CreateInBatches", "Save", "Update", "Updates", "UpdateColumn", "UpdateColumns", "Delete", "Exec"},
	BareCalls:         []string{"GetTx"},
	BareFields:        []string{"db"},
	FlagBareArguments: true,
	// A helper that returns a handle from GetTx or db would hide a bad write behind its own result
	// (helper(ctx).Create), which the scan cannot follow, so no function may return one.
	FlagBareReturns: true,
	ResultMethods:   []string{"Transaction"},
	// SearchParties hands its read-only handle to the subquery it builds. OutboxRepository.Save
	// writes outbox_events, which has no audit trigger (the audit migration ran before the table
	// was created and no later one adds it), so there is no audit user to lose; Relay owns its
	// transaction for the same reason.
	ExemptFuncs: []string{"SearchParties", "Save"},
}

func TestRepositoryNeverWritesOnTheBareConnection(t *testing.T) {
	found, err := writeguard.ScanDirs(writeGuardConfig, ".")
	require.NoError(t, err)
	assert.Empty(t, found,
		"these files write on a handle from GetTx or on db directly, bypassing withUser (which sets the audit user on the transaction that writes)")
}

// The Save exemption above rests on outbox_events having no audit trigger: when one is added the
// outbox write needs the same guard as the repository's, and this test says so.
func TestOutboxEventsHasNoAuditTrigger(t *testing.T) {
	db, _ := setupTestDB(t)
	var n int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.triggers
		WHERE trigger_schema = 'public' AND event_object_table = 'outbox_events'`).Scan(&n).Error)
	assert.Zero(t, n)
}

// Pins that this service's scan configuration reports a helper returning a GetTx handle
// (FlagBareReturns): turning the option off would leave the guard silently weaker.
func TestWriteGuardConfig_ReportsABareHandleReturnedFromAHelper(t *testing.T) {
	const helper = `package p
func writer(ctx context.Context) *gorm.DB { return GetTx(ctx, r.db) }
func f(ctx context.Context) { writer(ctx).Create(m) }`
	found, err := writeguard.BareWrites("helper.go", helper, writeGuardConfig)
	require.NoError(t, err)
	assert.Len(t, found, 1, "a helper returning a GetTx handle must be reported")
}
