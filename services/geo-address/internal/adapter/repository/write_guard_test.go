package repository_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/pkg/writeguard"
	"tmf/services/geo-address/internal/adapter/repository"
	"tmf/services/geo-address/internal/core/domain"
)

// POSTGRES_STANDARDS.md s.2 write guard, in geo-address's form. Like party (and unlike the
// services with a transaction manager) every write here sets the audit user itself, in the
// transaction that writes (withAuditUser), so a write on a bare context is not refused: it is
// attributed to the service's system user. What must hold is that no write reaches an audited
// table as the database login. Two guards pin it: a runtime one (every write method, on a bare
// and on a user context, leaves audit rows carrying exactly that user) and a source scan (no
// write is issued on the repository's own db field; writes use the tx parameter withAuditUser
// hands them).

func TestWrites_AreAuditedWithTheContextUserNeverTheDatabaseLogin(t *testing.T) {
	db := migratedDB(t, "geo_write_guard")
	reg := repository.NewRegister(db)
	recs := repository.NewRecords(db)
	var login string
	require.NoError(t, db.Raw(`SELECT session_user`).Scan(&login).Error)

	writes := map[string]func(ctx context.Context) error{
		"register address": func(ctx context.Context) error {
			_, err := reg.Register(ctx, domain.Address{Street: "Guard St " + uuid.NewString(), City: "Bonn"})
			return err
		},
		"touch address": func(ctx context.Context) error {
			a := domain.Address{Street: "Touch St " + uuid.NewString(), City: "Bonn"}
			id, err := reg.Register(ctx, a)
			if err != nil {
				return err
			}
			if err := db.Exec(`UPDATE addresses SET last_seen_at = now() - interval '3 days' WHERE id = ?`, id).Error; err != nil {
				return err
			}
			_, err = reg.Find(ctx, id)
			return err
		},
		"prune addresses": func(ctx context.Context) error {
			if err := db.Exec(`INSERT INTO addresses (id, fingerprint, street, city, last_seen_at) VALUES (?, ?, 'Old St', 'Bonn', now() - interval '3 years')`,
				uuid.NewString(), uuid.NewString()).Error; err != nil {
				return err
			}
			// The audit row of the setup insert is the test's, not the repository's.
			if err := db.Exec(`TRUNCATE audit.logged_actions`).Error; err != nil {
				return err
			}
			n, err := reg.Prune(ctx)
			if err == nil && n != 1 {
				err = errors.New("the prune deleted nothing")
			}
			return err
		},
		"prune validations and checks": func(ctx context.Context) error {
			if _, err := recs.SaveValidation(ctx, domain.Validation{State: "done", Result: "fail", Date: t0, Submitted: berlin}); err != nil {
				return err
			}
			if _, err := recs.SaveCheck(ctx, checkOf(t0, qualified("CFS_HSI"))); err != nil {
				return err
			}
			if err := db.Exec(`UPDATE address_validations SET validation_date = now() - interval '3 years'; UPDATE service_qualification_checks SET effective_date = now() - interval '3 years'`).Error; err != nil {
				return err
			}
			if err := db.Exec(`TRUNCATE audit.logged_actions`).Error; err != nil {
				return err
			}
			n, err := recs.Prune(ctx)
			if err == nil && n < 2 {
				err = errors.New("the prune deleted nothing")
			}
			return err
		},
		"save validation": func(ctx context.Context) error {
			_, err := recs.SaveValidation(ctx, domain.Validation{State: "done", Result: "fail", Date: t0, Submitted: berlin})
			return err
		},
		"save check with items": func(ctx context.Context) error {
			_, err := recs.SaveCheck(ctx, checkOf(t0, qualified("CFS_HSI")))
			return err
		},
		"save check without items": func(ctx context.Context) error {
			_, err := recs.SaveCheck(ctx, checkOf(t0))
			return err
		},
	}

	for _, c := range []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"bare", context.Background(), "system.geo-address"},
		{"user", context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice"), "alice"},
	} {
		for name, write := range writes {
			t.Run(name+"/"+c.name, func(t *testing.T) {
				require.NoError(t, db.Exec(`TRUNCATE audit.logged_actions`).Error)
				require.NoError(t, write(c.ctx))

				var users []string
				require.NoError(t, db.Raw(`SELECT DISTINCT user_name FROM audit.logged_actions`).Scan(&users).Error)
				assert.Equal(t, []string{c.want}, users)
				assert.NotContains(t, users, login)
			})
		}
	}
}

var writeGuardConfig = writeguard.Config{
	WriteMethods: []string{"Create", "CreateInBatches", "Save", "Update", "Updates", "UpdateColumn", "UpdateColumns", "Delete", "Exec"},
	BareFields:   []string{"db"},
	// Not FlagBareArguments: Register and Records hand db to withAuditUser, the exempt entry point.
	FlagBareArguments: false,
	// A helper that returns a handle from db would hide a bad write behind its own result
	// (helper(ctx).Create), which the scan cannot follow, so no function may return one.
	FlagBareReturns: true,
	ResultMethods:   []string{"Transaction"},
	// withAuditUser is the one place that receives the bare db: it opens the transaction and sets
	// the audit user as its first statement before handing the transaction to the write.
	ExemptFuncs: []string{"withAuditUser"},
}

func TestRepositoryNeverWritesOnTheBareConnection(t *testing.T) {
	found, err := writeguard.ScanDirs(writeGuardConfig, ".")
	require.NoError(t, err)
	assert.Empty(t, found,
		"these files write on db directly, bypassing withAuditUser (which sets the audit user on the transaction that writes)")
}

// Pins that the scan configuration reports a write on the bare db field and a helper returning
// it: loosening the configuration would leave the guard silently weaker.
func TestWriteGuardConfig_ReportsBareWrites(t *testing.T) {
	for name, src := range map[string]string{
		"direct write": `package p
func (r *R) f(ctx context.Context) { r.db.Create(m) }`,
		"returned handle": `package p
func (r *R) writer() *gorm.DB { return r.db }
func (r *R) f() { r.writer().Create(m) }`,
	} {
		found, err := writeguard.BareWrites("x.go", src, writeGuardConfig)
		require.NoError(t, err, name)
		assert.NotEmpty(t, found, name)
	}
}
