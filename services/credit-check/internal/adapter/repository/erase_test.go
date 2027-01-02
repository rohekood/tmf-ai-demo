package repository_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/services/credit-check/internal/adapter/repository"
	"tmf/services/credit-check/internal/core/domain"
)

var errInjected = errors.New("injected failure")

// failOn makes every statement of db that contains substr fail, until the returned function turns
// it off. A callback cannot be removed, so it reads the switch.
func failOn(t *testing.T, db *gorm.DB, substr string) (off func()) {
	t.Helper()
	var active atomic.Bool
	active.Store(true)
	hook := func(tx *gorm.DB) {
		if active.Load() && strings.Contains(tx.Statement.SQL.String(), substr) {
			_ = tx.AddError(errInjected)
		}
	}
	name := "fail:" + substr
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register(name, hook))
	require.NoError(t, db.Callback().Row().Before("gorm:row").Register(name, hook))
	return func() { active.Store(false) }
}

func seedHistory(t *testing.T, db *gorm.DB, id string, defaults int, arrears float64) {
	t.Helper()
	require.NoError(t, db.Exec(`INSERT INTO credit_history (customer_id, customer_since, defaults_last_24_months, arrears_amount)
		VALUES (?, '2021-02-03T04:05:06Z', ?, ?)`, id, defaults, arrears).Error)
}

func seedExemption(t *testing.T, db *gorm.DB, id string) {
	seedExemptionWithReason(t, db, id, "friend of Jane Doe")
}

func seedExemptionWithReason(t *testing.T, db *gorm.DB, id, reason string) {
	t.Helper()
	_, err := repository.NewExemptionStore(db, testKeys).Create(context.Background(), "op-1", domain.Exemption{
		CustomerID: id, Currency: "ALL", Reason: reason, GrantedBy: "op-1", ValidFrom: time.Now().Add(-time.Hour),
	})
	require.NoError(t, err)
}

func count(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
	return n
}

func ledgered(t *testing.T, db *gorm.DB, id string) bool {
	t.Helper()
	return count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys.CustomerRef(id)) == 1
}

type historyRow struct {
	CustomerID           string
	CustomerSince        *time.Time
	DefaultsLast24Months int `gorm:"column:defaults_last_24_months"`
	ArrearsAmount        float64
	ErasureRequestedAt   *time.Time
}

func historyOf(t *testing.T, db *gorm.DB, id string) []historyRow {
	t.Helper()
	var rows []historyRow
	require.NoError(t, db.Raw(`SELECT customer_id, customer_since, defaults_last_24_months, arrears_amount, erasure_requested_at
		FROM credit_history WHERE customer_id = ?`, id).Scan(&rows).Error)
	return rows
}

// auditMentions counts the audit rows that still hold text.
func auditMentions(t *testing.T, db *gorm.DB, text string) int64 {
	t.Helper()
	like := "%" + text + "%"
	return count(t, db, `SELECT count(*) FROM audit.logged_actions
		WHERE original_data::text LIKE ? OR new_data::text LIKE ? OR query LIKE ? OR user_name LIKE ?`, like, like, like, like)
}

// No arrears and no default: the history row and every exemption (revoked ones too) are deleted,
// the audit copies are redacted, the ledger holds the customer; another customer is untouched.
func TestErase_DeletesACleanHistoryAndTheExemptions(t *testing.T) {
	db := migrated(t, "erase_clean")
	ctx := context.Background()
	seedHistory(t, db, "erase-me", 0, 0)
	seedHistory(t, db, "other", 1, 9)
	seedExemption(t, db, "erase-me")
	seedExemption(t, db, "erase-me")
	seedExemptionWithReason(t, db, "other", "VIP")
	require.NoError(t, db.Exec(`UPDATE credit_exemptions SET revoked_at = now(), revoked_by = 'op-2' WHERE customer_id = 'erase-me' AND id = (SELECT id FROM credit_exemptions WHERE customer_id = 'erase-me' LIMIT 1)`).Error)
	started := time.Now()

	res, err := repository.NewErasureStore(db, testKeys).EraseCustomer(ctx, "erase-me")

	require.NoError(t, err)
	assert.EqualValues(t, 1, res.HistoryDeleted)
	assert.Zero(t, res.HistoryRetained)
	assert.EqualValues(t, 2, res.Exemptions)
	assert.Positive(t, res.AuditRows)
	assert.False(t, res.Retained())
	assert.Empty(t, historyOf(t, db, "erase-me"))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM credit_exemptions WHERE customer_id = 'erase-me'`))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM credit_exemptions WHERE customer_id = 'other'`))
	assert.Len(t, historyOf(t, db, "other"), 1)
	assert.True(t, ledgered(t, db, "erase-me"))
	assert.False(t, ledgered(t, db, "other"))
	assert.Zero(t, auditMentions(t, db, "erase-me"), "the audit copies name no longer the customer")
	assert.Zero(t, auditMentions(t, db, "Jane Doe"), "the free-text reason is gone from the audit copies")
	assert.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data ->> 'redacted' = 'true' OR original_data ->> 'redacted' = 'true'`))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action_tstamp_clk > ? AND user_name <> 'system.credit-check'`, started),
		"the erase is audited as the system user")
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'credit_history' AND new_data ->> 'customer_id' = 'other'`),
		"the other customer's audit row is intact")
}

// Open arrears: the row is kept under the customer id, restricted, without the tenure date.
func TestErase_KeepsAHistoryWithOpenArrearsRestricted(t *testing.T) {
	db := migrated(t, "erase_arrears")
	seedHistory(t, db, "erase-me", 0, 120.5)

	res, err := repository.NewErasureStore(db, testKeys).EraseCustomer(context.Background(), "erase-me")

	require.NoError(t, err)
	assert.Zero(t, res.HistoryDeleted)
	assert.EqualValues(t, 1, res.HistoryRetained)
	assert.True(t, res.Retained())
	rows := historyOf(t, db, "erase-me")
	require.Len(t, rows, 1, "kept under the customer id")
	assert.NotNil(t, rows[0].ErasureRequestedAt, "restricted")
	assert.Nil(t, rows[0].CustomerSince, "the tenure date is not needed for debt recovery")
	assert.InDelta(t, 120.5, rows[0].ArrearsAmount, 0.001)
	assert.True(t, ledgered(t, db, "erase-me"))
}

// A recent default alone keeps the row too.
func TestErase_KeepsAHistoryWithARecentDefaultRestricted(t *testing.T) {
	db := migrated(t, "erase_default")
	seedHistory(t, db, "erase-me", 2, 0)

	res, err := repository.NewErasureStore(db, testKeys).EraseCustomer(context.Background(), "erase-me")

	require.NoError(t, err)
	assert.EqualValues(t, 1, res.HistoryRetained)
	rows := historyOf(t, db, "erase-me")
	require.Len(t, rows, 1)
	assert.NotNil(t, rows[0].ErasureRequestedAt)
	assert.Equal(t, 2, rows[0].DefaultsLast24Months)
}

// The audit copies of a kept row are redacted too: only the figures the debt recovery needs stay,
// and the customer id in them is the tombstone id.
func TestErase_RedactsTheAuditCopiesOfAKeptRow(t *testing.T) {
	db := migrated(t, "erase_kept_audit")
	seedHistory(t, db, "erase-me", 0, 10)

	_, err := repository.NewErasureStore(db, testKeys).EraseCustomer(context.Background(), "erase-me")

	require.NoError(t, err)
	assert.Zero(t, auditMentions(t, db, "erase-me"))
	var keys []string
	require.NoError(t, db.Raw(`SELECT DISTINCT k FROM audit.logged_actions, jsonb_object_keys(new_data) AS k WHERE table_name = 'credit_history' AND new_data ->> 'redacted' = 'true' ORDER BY k`).Scan(&keys).Error)
	assert.NotContains(t, keys, "customer_since")
	assert.Contains(t, keys, "arrears_amount")
	var ids []string
	require.NoError(t, db.Raw(`SELECT DISTINCT new_data ->> 'customer_id' FROM audit.logged_actions WHERE table_name = 'credit_history' AND new_data ->> 'redacted' = 'true'`).Scan(&ids).Error)
	require.Len(t, ids, 1)
	assert.True(t, erasure.IsTombstoneID(ids[0]), ids[0])
}

// A customer the service does not know is nothing found, a success, and still tombstoned.
func TestErase_UnknownCustomerIsNothingFoundButLedgered(t *testing.T) {
	db := migrated(t, "erase_unknown")

	res, err := repository.NewErasureStore(db, testKeys).EraseCustomer(context.Background(), "nobody")

	require.NoError(t, err)
	assert.False(t, res.Found())
	assert.True(t, ledgered(t, db, "nobody"))
}

// A second delivery changes nothing: a kept row keeps its first request time, a deleted history
// stays deleted, the result is the same and the ledger has one entry.
func TestErase_ReplayIsIdempotent(t *testing.T) {
	db := migrated(t, "erase_replay")
	ctx := context.Background()
	store := repository.NewErasureStore(db, testKeys)
	seedHistory(t, db, "kept", 0, 5)
	seedHistory(t, db, "gone", 0, 0)
	seedExemption(t, db, "gone")

	first, err := store.EraseCustomer(ctx, "kept")
	require.NoError(t, err)
	at := historyOf(t, db, "kept")[0].ErasureRequestedAt
	require.NotNil(t, at)
	time.Sleep(20 * time.Millisecond)
	second, err := store.EraseCustomer(ctx, "kept")
	require.NoError(t, err)

	assert.Equal(t, first.HistoryRetained, second.HistoryRetained)
	assert.Zero(t, second.HistoryDeleted)
	rows := historyOf(t, db, "kept")
	require.Len(t, rows, 1)
	assert.True(t, at.Equal(*rows[0].ErasureRequestedAt), "the retention clock is not restarted by a redelivery")
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM erased_customers WHERE customer_ref = ?`, testKeys.CustomerRef("kept")))

	_, err = store.EraseCustomer(ctx, "gone")
	require.NoError(t, err)
	again, err := store.EraseCustomer(ctx, "gone")
	require.NoError(t, err)
	assert.False(t, again.Found())
	assert.Zero(t, auditMentions(t, db, "gone"))
}

// An erase that fails at any statement changes nothing: all or nothing.
func TestErase_FailureAtAnyStepRollsBack(t *testing.T) {
	for _, step := range []string{
		"set_config", "pg_advisory_xact_lock", "DELETE FROM credit_exemptions", "DELETE FROM credit_history",
		"SELECT outcome FROM erased_customers", "UPDATE credit_history", "SELECT count(*) FROM credit_history", "audit.redact_subject", "INSERT INTO erased_customers",
	} {
		t.Run(step, func(t *testing.T) {
			db := migrated(t, "erase_fail_"+strings.NewReplacer(" ", "_", "(", "", ")", "", "*", "", ".", "_").Replace(strings.ToLower(step)))
			seedHistory(t, db, "keep-me", 0, 7)
			seedHistory(t, db, "drop-me", 0, 0)
			seedExemption(t, db, "keep-me")
			store := repository.NewErasureStore(db, testKeys)
			off := failOn(t, db, step)

			_, err := store.EraseCustomer(context.Background(), "keep-me")
			require.ErrorIs(t, err, errInjected)
			_, err = store.EraseCustomer(context.Background(), "drop-me")
			require.ErrorIs(t, err, errInjected)

			off()
			assert.Len(t, historyOf(t, db, "keep-me"), 1)
			assert.Nil(t, historyOf(t, db, "keep-me")[0].ErasureRequestedAt, "not restricted by a rolled-back erase")
			assert.Len(t, historyOf(t, db, "drop-me"), 1)
			assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM credit_exemptions WHERE customer_id = 'keep-me'`))
			assert.False(t, ledgered(t, db, "keep-me"))
			assert.False(t, ledgered(t, db, "drop-me"))
			_, err = store.EraseCustomer(context.Background(), "keep-me")
			require.NoError(t, err, "the redelivery succeeds")
		})
	}
}

// A late evt.customer.created|updated after the erase writes nothing: not a new row for a deleted
// history, not a change of a kept one.
func TestRecordCustomerSince_AfterTheEraseWritesNothing(t *testing.T) {
	db := migrated(t, "since_after_erase")
	ctx := context.Background()
	seedHistory(t, db, "gone", 0, 0)
	seedHistory(t, db, "kept", 3, 0)
	require.NoError(t, db.Exec(`UPDATE credit_history SET customer_since = '2022-01-01T00:00:00Z' WHERE customer_id = 'kept'`).Error)
	_, err := repository.NewErasureStore(db, testKeys).EraseCustomer(ctx, "gone")
	require.NoError(t, err)
	_, err = repository.NewErasureStore(db, testKeys).EraseCustomer(ctx, "kept")
	require.NoError(t, err)
	before := count(t, db, `SELECT count(*) FROM audit.logged_actions`)
	store := repository.NewCustomerSinceStore(db, testKeys)

	require.NoError(t, store.RecordCustomerSince(ctx, "gone", time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC)))
	require.NoError(t, store.RecordCustomerSince(ctx, "kept", time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC)))

	assert.Empty(t, historyOf(t, db, "gone"), "a late update does not recreate the deleted history")
	rows := historyOf(t, db, "kept")
	require.Len(t, rows, 1)
	assert.Nil(t, rows[0].CustomerSince, "a late update does not change the kept row")
	assert.Equal(t, before, count(t, db, `SELECT count(*) FROM audit.logged_actions`), "and writes (and audits) nothing")
}

// The restriction is also enforced by the row itself: once the ledger entry is pruned (4.5), a late
// event still cannot touch a restricted row.
func TestRecordCustomerSince_NeverUpdatesARestrictedRow(t *testing.T) {
	db := migrated(t, "since_restricted")
	ctx := context.Background()
	seedHistory(t, db, "kept", 0, 4)
	_, err := repository.NewErasureStore(db, testKeys).EraseCustomer(ctx, "kept")
	require.NoError(t, err)
	require.NoError(t, db.Exec(`DELETE FROM erased_customers`).Error)

	require.NoError(t, repository.NewCustomerSinceStore(db, testKeys).RecordCustomerSince(ctx, "kept", time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC)))

	rows := historyOf(t, db, "kept")
	require.Len(t, rows, 1)
	assert.Nil(t, rows[0].CustomerSince)
}

func TestRecordCustomerSince_ReportsATransactionOrLedgerFailure(t *testing.T) {
	for _, step := range []string{"pg_advisory_xact_lock", "SELECT EXISTS", "INSERT INTO credit_history"} {
		t.Run(step, func(t *testing.T) {
			db := migrated(t, "since_fail_"+strings.NewReplacer(" ", "_").Replace(strings.ToLower(step)))
			failOn(t, db, step)
			err := repository.NewCustomerSinceStore(db, testKeys).RecordCustomerSince(context.Background(), "c-1", time.Now())
			require.ErrorIs(t, err, errInjected)
			assert.Empty(t, historyOf(t, db, "c-1"))
		})
	}
}

// An exemption cannot be granted to a customer who has been erased: the admin API would otherwise
// store the customer's id and a free-text reason again.
func TestExemptionCreate_RefusesAnErasedCustomer(t *testing.T) {
	db := migrated(t, "ex_erased")
	ctx := context.Background()
	_, err := repository.NewErasureStore(db, testKeys).EraseCustomer(ctx, "erase-me")
	require.NoError(t, err)
	store := repository.NewExemptionStore(db, testKeys)

	_, err = store.Create(ctx, "op-1", domain.Exemption{CustomerID: "erase-me", Currency: "ALL", Reason: "VIP", GrantedBy: "op-1", ValidFrom: time.Now().Add(-time.Hour)})
	require.ErrorIs(t, err, domain.ErrCustomerErased)
	assert.NotContains(t, err.Error(), "erase-me", "the refusal does not repeat the id")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM credit_exemptions`))
	// Another customer is unaffected.
	_, err = store.Create(ctx, "op-1", domain.Exemption{CustomerID: "someone", Currency: "ALL", Reason: "VIP", GrantedBy: "op-1", ValidFrom: time.Now().Add(-time.Hour)})
	require.NoError(t, err)
}

func TestExemptionCreate_ReportsALedgerFailure(t *testing.T) {
	for _, step := range []string{"pg_advisory_xact_lock", "SELECT EXISTS"} {
		t.Run(step, func(t *testing.T) {
			db := migrated(t, "ex_ledger_fail_"+strings.NewReplacer(" ", "_").Replace(strings.ToLower(step)))
			failOn(t, db, step)
			_, err := repository.NewExemptionStore(db, testKeys).Create(context.Background(), "op-1",
				domain.Exemption{CustomerID: "c-1", Currency: "ALL", Reason: "VIP", GrantedBy: "op-1", ValidFrom: time.Now().Add(-time.Hour)})
			require.ErrorIs(t, err, errInjected)
			assert.Zero(t, count(t, db, `SELECT count(*) FROM credit_exemptions`))
		})
	}
}

// A kept row is still what a credit check reads (the debt-recovery and fraud-check purpose).
func TestFind_StillReadsARestrictedRow(t *testing.T) {
	db := migrated(t, "find_restricted")
	seedHistory(t, db, "kept", 1, 33)
	_, err := repository.NewErasureStore(db, testKeys).EraseCustomer(context.Background(), "kept")
	require.NoError(t, err)

	got, err := repository.NewHistoryStore(db).Find(context.Background(), "kept")

	require.NoError(t, err)
	assert.Equal(t, 1, got.DefaultsLast24Months)
	assert.InDelta(t, 33, got.ArrearsAmount, 0.001)
	assert.True(t, got.CustomerSince.IsZero())
}

// An erase racing a late event for the same customer ends the same way whoever commits first: no
// row for the customer is left.
func TestErase_RacingALateEventLeavesNoRow(t *testing.T) {
	db := migrated(t, "erase_race")
	ctx := context.Background()
	since := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 15; i++ {
		id := "race-" + time.Now().Format("150405.000000000")
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			assert.NoError(t, repository.NewCustomerSinceStore(db, testKeys).RecordCustomerSince(ctx, id, since))
		}()
		go func() {
			defer wg.Done()
			_, err := repository.NewErasureStore(db, testKeys).EraseCustomer(ctx, id)
			assert.NoError(t, err)
		}()
		wg.Wait()
		assert.Empty(t, historyOf(t, db, id), "iteration %d", i)
	}
}

// --- retention ---

func setRequested(t *testing.T, db *gorm.DB, id string, ago string) {
	t.Helper()
	require.NoError(t, db.Exec(`UPDATE credit_history SET erasure_requested_at = now() - ?::interval WHERE customer_id = ?`, ago, id).Error)
}

func TestPurgeRestricted_DeletesWhatNothingJustifiesOrThePeriodEnded(t *testing.T) {
	db := migrated(t, "purge")
	ctx := context.Background()
	erase := repository.NewErasureStore(db, testKeys)
	// Four kept rows, plus one live row with no arrears and no default.
	seedHistory(t, db, "still-owes", 0, 50)
	seedHistory(t, db, "settled", 0, 50)
	seedHistory(t, db, "default-only", 1, 0)
	seedHistory(t, db, "expired", 2, 80)
	seedHistory(t, db, "live-clean", 0, 0)
	for _, id := range []string{"still-owes", "settled", "default-only", "expired"} {
		_, err := erase.EraseCustomer(ctx, id)
		require.NoError(t, err)
	}
	// "settled": the operator zeroes the arrears. "expired": 25 months have passed. "default-only": 23.
	require.NoError(t, db.Exec(`UPDATE credit_history SET arrears_amount = 0 WHERE customer_id = 'settled'`).Error)
	require.NoError(t, db.Exec(`UPDATE credit_history SET defaults_last_24_months = 0 WHERE customer_id = 'settled'`).Error)
	setRequested(t, db, "expired", "25 months")
	setRequested(t, db, "default-only", "23 months")
	setRequested(t, db, "still-owes", "1 month")

	n, err := repository.NewErasureStore(db, testKeys).PurgeRestricted(ctx, 24)

	require.NoError(t, err)
	assert.EqualValues(t, 2, n)
	assert.Empty(t, historyOf(t, db, "settled"), "settled: nothing justifies the row any more")
	assert.Empty(t, historyOf(t, db, "expired"), "24 months after the request, whatever is owed")
	assert.Len(t, historyOf(t, db, "still-owes"), 1)
	assert.Len(t, historyOf(t, db, "default-only"), 1, "a default is held for the period")
	assert.Len(t, historyOf(t, db, "live-clean"), 1, "a live row is never touched by the job")
	assert.Zero(t, auditMentions(t, db, "settled"), "the delete's audit row is redacted")
	assert.Zero(t, auditMentions(t, db, "expired"))
	assert.Positive(t, auditMentions(t, db, "live-clean"))

	n, err = repository.NewErasureStore(db, testKeys).PurgeRestricted(ctx, 24)
	require.NoError(t, err)
	assert.Zero(t, n, "nothing more to purge")

	// A shorter period is a configuration change, not a code one.
	n, err = repository.NewErasureStore(db, testKeys).PurgeRestricted(ctx, 12)
	require.NoError(t, err)
	assert.EqualValues(t, 1, n, "default-only was requested 23 months ago: not over at 24, over at 12")
}

func TestPurgeRestricted_ShorterPeriodDeletes(t *testing.T) {
	db := migrated(t, "purge_short")
	ctx := context.Background()
	seedHistory(t, db, "default-only", 1, 0)
	_, err := repository.NewErasureStore(db, testKeys).EraseCustomer(ctx, "default-only")
	require.NoError(t, err)
	setRequested(t, db, "default-only", "13 months")

	n, err := repository.NewErasureStore(db, testKeys).PurgeRestricted(ctx, 12)

	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
}

func TestPurgeRestricted_RunsAsTheSystemUser(t *testing.T) {
	db := migrated(t, "purge_user")
	ctx := context.Background()
	seedHistory(t, db, "x", 0, 1)
	_, err := repository.NewErasureStore(db, testKeys).EraseCustomer(ctx, "x")
	require.NoError(t, err)
	require.NoError(t, db.Exec(`UPDATE credit_history SET arrears_amount = 0, defaults_last_24_months = 0 WHERE customer_id = 'x'`).Error)
	started := time.Now()

	_, err = repository.NewErasureStore(db, testKeys).PurgeRestricted(ctx, 24)

	require.NoError(t, err)
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action = 'D' AND action_tstamp_clk >= ? AND user_name = 'system.credit-check'`, started))
}

func TestPurgeRestricted_FailureAtAnyStepRollsBack(t *testing.T) {
	for _, step := range []string{"set_config", "DELETE FROM credit_history", "audit.redact_subject"} {
		t.Run(step, func(t *testing.T) {
			db := migrated(t, "purge_fail_"+strings.NewReplacer(" ", "_", ".", "_").Replace(strings.ToLower(step)))
			ctx := context.Background()
			seedHistory(t, db, "x", 0, 1)
			_, err := repository.NewErasureStore(db, testKeys).EraseCustomer(ctx, "x")
			require.NoError(t, err)
			require.NoError(t, db.Exec(`UPDATE credit_history SET arrears_amount = 0 WHERE customer_id = 'x'`).Error)
			off := failOn(t, db, step)

			_, err = repository.NewErasureStore(db, testKeys).PurgeRestricted(ctx, 24)

			require.ErrorIs(t, err, errInjected)
			off()
			assert.Len(t, historyOf(t, db, "x"), 0+1, "the row is still there")
		})
	}
}

// --- migrations ---

func migrationText(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "infrastructure", "postgres", "migrations", name))
	require.NoError(t, err)
	return string(b)
}

// auditRedactConfig is what this service decides about the audit redaction: what a redacted row of
// each personal table keeps. The customer_since date, the exemption's reason and the operator names
// are dropped.
func auditRedactConfig() erasure.AuditRedactConfig {
	return erasure.AuditRedactConfig{
		AppRole: "CURRENT_USER",
		Tables: []erasure.AuditTable{
			{Name: "credit_history", Keep: []string{"defaults_last_24_months", "arrears_amount", "created_at", "updated_at", "erasure_requested_at"}},
			{Name: "credit_exemptions", Keep: []string{"id", "currency", "valid_from", "valid_until", "revoked_at", "created_at", "updated_at"}},
		},
	}
}

// The committed migrations are the kit's rendering of its templates, so every service has the same
// SQL; a hand edit or a changed template shows here.
func TestMigrations000004And000006AreTheKitsTemplates(t *testing.T) {
	up, down := erasure.LedgerMigration()
	assert.Equal(t, up, migrationText(t, "000004_erased_customers.up.sql"))
	assert.Equal(t, down, migrationText(t, "000004_erased_customers.down.sql"))
	auditUp, auditDown, err := erasure.AuditRedactMigration(auditRedactConfig())
	require.NoError(t, err)
	assert.Equal(t, auditUp, migrationText(t, "000006_audit_redact_subject.up.sql"))
	assert.Equal(t, auditDown, migrationText(t, "000006_audit_redact_subject.down.sql"))
}

// The whitelist keeps every column of the two tables except the personal ones: a column added later
// must be decided here, not leak into a redacted audit row by default.
func TestAuditWhitelistCoversTheNonPersonalColumns(t *testing.T) {
	db := migrated(t, "audit_whitelist")
	up := migrationText(t, "000006_audit_redact_subject.up.sql")
	start := strings.Index(up, "$cfg$") + len("$cfg$")
	end := strings.Index(up[start:], "$cfg$") + start
	var cfg map[string]struct {
		Keep []string `json:"keep"`
	}
	require.NoError(t, json.Unmarshal([]byte(up[start:end]), &cfg))
	dropped := map[string]map[string]bool{
		"credit_history":    {"customer_id": true, "customer_since": true},
		"credit_exemptions": {"customer_id": true, "reason": true, "granted_by": true, "revoked_by": true},
	}
	for table, drop := range dropped {
		var cols []string
		require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = ? AND table_schema = 'public' ORDER BY ordinal_position`, table).Scan(&cols).Error)
		kept := map[string]bool{}
		for _, k := range cfg[table].Keep {
			kept[k] = true
		}
		for _, c := range cols {
			if drop[c] {
				assert.False(t, kept[c], "%s.%s must not be kept", table, c)
				continue
			}
			assert.True(t, kept[c], "column %s.%s is neither kept nor deliberately dropped: decide it", table, c)
		}
	}
}

// 000004 to 000006 round-trip: down removes what up created, up again recreates it.
func TestMigrations000004To000006RoundTrip(t *testing.T) {
	db, m := freshDB(t, "erase_migrations")
	exists := func(reg string) bool {
		var ok bool
		require.NoError(t, db.Raw(`SELECT to_regclass(?) IS NOT NULL`, reg).Scan(&ok).Error)
		return ok
	}
	hasFunc := func() bool {
		var ok bool
		require.NoError(t, db.Raw(`SELECT EXISTS (SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace WHERE n.nspname = 'audit' AND p.proname = 'redact_subject')`).Scan(&ok).Error)
		return ok
	}
	hasColumn := func() bool {
		var ok bool
		require.NoError(t, db.Raw(`SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'credit_history' AND column_name = 'erasure_requested_at')`).Scan(&ok).Error)
		return ok
	}

	require.NoError(t, m.Up())
	assert.True(t, exists("erased_customers"))
	assert.True(t, hasColumn())
	assert.True(t, hasFunc())
	assert.True(t, exists("idx_credit_history_restricted"))

	require.NoError(t, m.Migrate(3))
	assert.False(t, exists("erased_customers"))
	assert.False(t, hasColumn())
	assert.False(t, hasFunc())
	assert.False(t, exists("idx_credit_history_restricted"))

	require.NoError(t, m.Up())
	assert.True(t, exists("erased_customers"))
	assert.True(t, hasColumn())
	assert.True(t, hasFunc())
}

// A redelivery after a lost confirmation (the commit succeeded, the publish failed) reports the
// outcome of the first delivery, read from the tombstone ledger, not what the redelivery itself
// deleted (nothing). Each outcome is pinned, including retained after the retention job deleted the
// kept row, and a ledger row written before migration 000012 (no stored outcome) is derived from the run.
func TestErase_RedeliveryReportsTheFirstOutcomeFromTheLedger(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		seed func(db *gorm.DB)
		want erasure.Outcome
	}{
		"erased":        {func(db *gorm.DB) { seedHistory(t, db, "c", 0, 0) }, erasure.OutcomeErased},
		"exemption":     {func(db *gorm.DB) { seedExemption(t, db, "c") }, erasure.OutcomeErased},
		"retained":      {func(db *gorm.DB) { seedHistory(t, db, "c", 0, 5) }, erasure.OutcomeRetained},
		"nothing_found": {func(db *gorm.DB) {}, erasure.OutcomeNothingFound},
	} {
		t.Run(name, func(t *testing.T) {
			db := migrated(t, "erase_outcome_"+strings.ReplaceAll(name, "_", ""))
			tc.seed(db)
			store := repository.NewErasureStore(db, testKeys)

			first, err := store.EraseCustomer(ctx, "c")
			require.NoError(t, err)
			again, err := store.EraseCustomer(ctx, "c")
			require.NoError(t, err)

			assert.Equal(t, tc.want, first.Outcome)
			assert.Equal(t, tc.want, again.Outcome, "a redelivery reports the first outcome")
		})
	}

	t.Run("retained survives the retention purge", func(t *testing.T) {
		db := migrated(t, "erase_outcome_purged")
		seedHistory(t, db, "c", 0, 5)
		store := repository.NewErasureStore(db, testKeys)
		first, err := store.EraseCustomer(ctx, "c")
		require.NoError(t, err)
		setRequested(t, db, "c", "5 years")
		n, err := store.PurgeRestricted(ctx, 24)
		require.NoError(t, err)
		require.EqualValues(t, 1, n)

		again, err := store.EraseCustomer(ctx, "c")

		require.NoError(t, err)
		assert.Equal(t, erasure.OutcomeRetained, first.Outcome)
		assert.Equal(t, erasure.OutcomeRetained, again.Outcome, "the row is gone but the first outcome stands")
		assert.Zero(t, again.HistoryRetained)
	})

	t.Run("a ledger row without an outcome is derived from the run", func(t *testing.T) {
		db := migrated(t, "erase_outcome_legacy")
		seedHistory(t, db, "c", 0, 5)
		store := repository.NewErasureStore(db, testKeys)
		_, err := store.EraseCustomer(ctx, "c")
		require.NoError(t, err)
		require.NoError(t, db.Exec(`UPDATE erased_customers SET outcome = NULL`).Error)

		again, err := store.EraseCustomer(ctx, "c")

		require.NoError(t, err)
		assert.Equal(t, erasure.OutcomeRetained, again.Outcome, "the kept row is still there")
		assert.Zero(t, count(t, db, `SELECT count(*) FROM erased_customers WHERE outcome IS NOT NULL`), "an unknown first outcome is not guessed into the ledger")
	})
}

// The ledger keeps the outcome as a closed set, and the outcome is no personal data.
func TestMigration000012_LedgerOutcomeColumn(t *testing.T) {
	db, m := freshDB(t, "ledger_outcome_col")
	hasColumn := func() bool {
		var ok bool
		require.NoError(t, db.Raw(`SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name = 'erased_customers' AND column_name = 'outcome')`).Scan(&ok).Error)
		return ok
	}
	require.NoError(t, m.Migrate(12))
	require.True(t, hasColumn())
	require.Error(t, db.Exec(`INSERT INTO erased_customers (customer_ref, outcome) VALUES ('x', 'bogus')`).Error)
	require.NoError(t, db.Exec(`INSERT INTO erased_customers (customer_ref, outcome) VALUES ('x', 'retained'), ('y', NULL)`).Error)

	require.NoError(t, m.Steps(-1))
	assert.False(t, hasColumn(), "down drops the column")
	assert.EqualValues(t, 2, count(t, db, `SELECT count(*) FROM erased_customers`))
	require.NoError(t, m.Steps(1))
	assert.True(t, hasColumn())
	assert.EqualValues(t, 2, count(t, db, `SELECT count(*) FROM erased_customers`))
	require.NoError(t, db.Exec(migrationText(t, "000012_erased_customers_outcome.up.sql")).Error, "the up file is idempotent")
}

// 000011 re-creates audit.redact_subject with PseudonymiseActor (PERSONAL_DATA.md 4.8, owner
// decision 2026-12-29): the same whitelist rendered with the opt-in, as a new migration because
// 000006 is applied. Its down restores the body 000006 created, so it is 000006's up.
func TestMigration000011_IsTheKitsTemplateWithTheOptIn(t *testing.T) {
	cfg := auditRedactConfig()
	cfg.PseudonymiseActor = true
	up, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	assert.Equal(t, up, migrationText(t, "000011_audit_redact_pseudonymise_actor.up.sql"))
	assert.Contains(t, up, "PseudonymiseActor is on")
	assert.Equal(t, migrationText(t, "000006_audit_redact_subject.up.sql"), migrationText(t, "000011_audit_redact_pseudonymise_actor.down.sql"), "down restores the previous body")
}

// 000013 to 000016 adopt the kit's indexed lookup of audit.redact_subject (task
// real-gdpr-erasure-audit-redact-index-credit-check): one CREATE INDEX CONCURRENTLY file per index,
// in the kit's order, then the function re-rendered with IndexedLookup. The files are exactly the
// kit's rendering, so a hand edit or a changed template shows here.
func TestMigrations000013To000016AreTheKitsIndexedLookup(t *testing.T) {
	cfg := auditRedactConfig()
	cfg.PseudonymiseActor = true
	ms, err := erasure.AuditRedactIndexMigrations(cfg)
	require.NoError(t, err)
	require.Len(t, ms, 3, "customer_id original and new, and user_name")
	for i, m := range ms {
		base := fmt.Sprintf("%06d_%s", 13+i, m.Name)
		assert.Equal(t, m.Up, migrationText(t, base+".up.sql"))
		assert.Equal(t, m.Down, migrationText(t, base+".down.sql"))
	}
	cfg.IndexedLookup = true
	up, _, err := erasure.AuditRedactMigration(cfg)
	require.NoError(t, err)
	assert.Equal(t, up, migrationText(t, "000016_audit_redact_indexed_lookup.up.sql"))
	assert.Equal(t, migrationText(t, "000011_audit_redact_pseudonymise_actor.up.sql"), migrationText(t, "000016_audit_redact_indexed_lookup.down.sql"), "down restores the previous body")
}

// From version 12 with audit rows in place, 000013 to 000016 build valid indexes and an erase
// redacts exactly the rows the unindexed function did; walking down to 12 and erasing again
// (the older function, the indexes dropped) redacts the same.
func TestMigrations000013To000016_IndexesAreValidAndEraseRedactsTheSameRows(t *testing.T) {
	const customer = "0a1b2c3d-0000-4000-8000-abcdef012345"
	seed := func(db *gorm.DB) {
		seedHistory(t, db, "someone-else", 0, 5)
		seedHistory(t, db, customer, 0, 5)
		seedExemption(t, db, customer)
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", customer).Error; err != nil {
				return err
			}
			return tx.Exec(`UPDATE credit_history SET arrears_amount = 6 WHERE customer_id = 'someone-else'`).Error
		}))
	}
	redactedRows := func(db *gorm.DB) []string {
		var rows []string
		require.NoError(t, db.Raw(`SELECT table_name || ':' || action || ':' || (user_name LIKE 'erased-%')::text || ':' || (new_data ->> 'redacted' IS NOT NULL)::text
			FROM audit.logged_actions WHERE query IS NULL ORDER BY table_name, action, 1`).Scan(&rows).Error)
		return rows
	}
	run := func(name string, target uint) []string {
		db, m := freshDB(t, name)
		require.NoError(t, m.Migrate(12))
		seed(db)
		require.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions`))
		if target > 12 {
			require.NoError(t, m.Up())
			assert.EqualValues(t, 3, count(t, db, `SELECT count(*) FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
				JOIN pg_namespace n ON n.oid = c.relnamespace
				WHERE n.nspname = 'audit' AND c.relname LIKE 'audit_redact_%' AND i.indisvalid AND i.indisready`), "the three indexes are valid")
		}
		_, err := repository.NewErasureStore(db, testKeys).EraseCustomer(context.Background(), customer)
		require.NoError(t, err)
		assert.Zero(t, auditMentionsFold(t, db, customer))
		return redactedRows(db)
	}
	indexed := run("erase_indexed", 16)
	scanning := run("erase_scanning", 12)
	assert.NotEmpty(t, indexed)
	assert.Equal(t, scanning, indexed, "the indexed function redacts the same rows")
}

// The function migration's down restores the scanning body and the index downs drop the indexes:
// nothing is lost, and the older function works with the indexes in place.
func TestMigrations000013To000016_WalkDownAndUp(t *testing.T) {
	db, m := freshDB(t, "index_roundtrip")
	indexes := func() int64 {
		return count(t, db, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'audit' AND indexname LIKE 'audit_redact_%'`)
	}
	require.NoError(t, m.Up())
	assert.EqualValues(t, 3, indexes())
	require.NoError(t, m.Steps(-1))
	assert.EqualValues(t, 3, indexes(), "rolling back the function keeps the indexes, the older function works with them")
	var body string
	require.NoError(t, db.Raw(`SELECT prosrc FROM pg_proc WHERE proname = 'redact_subject'`).Scan(&body).Error)
	assert.NotContains(t, body, "a.original_data ->> 'customer_id' = p_subject OR", "the scanning body is back")
	require.NoError(t, m.Up())
	require.NoError(t, db.Raw(`SELECT prosrc FROM pg_proc WHERE proname = 'redact_subject'`).Scan(&body).Error)
	assert.Contains(t, body, "a.original_data ->> 'customer_id' = p_subject OR", "the indexed body")
	require.NoError(t, m.Steps(-1))
	require.NoError(t, m.Steps(-3))
	assert.Zero(t, indexes())
	require.NoError(t, m.Up())
	assert.EqualValues(t, 3, indexes())
}

// The erase replaces an audit user_name equal to the customer by the tombstone id, on every audit
// row, also one about another customer; an operator or the system user stays. Nothing in the
// service writes a customer id as the actor today (events write as the system user, exemptions as
// the operator), so this row is forged with the setting the audit trigger reads: it pins that the
// service meets the owner decision by construction, whatever writes a customer id as actor later.
func TestErase_PseudonymisesTheCustomersOwnActorName(t *testing.T) {
	db := migrated(t, "erase_actor")
	const customer = "0a1b2c3d-0000-4000-8000-abcdef012345"
	seedHistory(t, db, "someone-else", 0, 5)
	seedHistory(t, db, customer, 0, 5)
	seedExemption(t, db, customer)
	actAs := func(actor, sql string, args ...any) {
		t.Helper()
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", actor).Error; err != nil {
				return err
			}
			return tx.Exec(sql, args...).Error
		}))
	}
	actAs(customer, `UPDATE credit_history SET arrears_amount = 6 WHERE customer_id = 'someone-else'`)
	actAs(customer, `UPDATE credit_history SET arrears_amount = 6 WHERE customer_id = ?`, customer)
	actAs("staff.bob", `UPDATE credit_history SET arrears_amount = 7 WHERE customer_id = 'someone-else'`)
	require.EqualValues(t, 2, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, customer))

	_, err := repository.NewErasureStore(db, testKeys).EraseCustomer(context.Background(), customer)

	require.NoError(t, err)
	assert.Zero(t, auditMentionsFold(t, db, customer), "the id is gone from user_name, data and statement text")
	assert.EqualValues(t, 2, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name LIKE 'erased-%'`))
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'staff.bob'`), "an operator name is kept")
	assert.Positive(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'system.credit-check'`), "the system user is kept")
	assert.EqualValues(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data ->> 'customer_id' = 'someone-else' AND user_name LIKE 'erased-%' AND query IS NULL AND new_data ->> 'redacted' IS NULL`),
		"the other customer's row keeps its data and loses only the actor and the statement")
}
