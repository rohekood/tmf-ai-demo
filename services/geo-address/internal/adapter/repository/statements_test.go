package repository_test

import (
	"context"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/services/geo-address/internal/adapter/repository"
)

var callbackSeq atomic.Int64

// countSQL counts the statements that contain part which GORM runs on db from now on.
func countSQL(t *testing.T, db *gorm.DB, part string) *atomic.Int64 {
	t.Helper()
	n := new(atomic.Int64)
	id := callbackSeq.Add(1)
	count := func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), part) {
			n.Add(1)
		}
	}
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("test:count-raw-"+strconv.FormatInt(id, 10), count))
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:count-query-"+strconv.FormatInt(id, 10), count))
	require.NoError(t, db.Callback().Row().After("gorm:row").Register("test:count-row-"+strconv.FormatInt(id, 10), count))
	return n
}

// A read inside the day bucket must not open a write transaction: the touch UPDATE repeats the
// time guard, so it would do nothing, but it would still be a statement (and a transaction) per
// read. Dropping the time.Since check in Find is caught here by the statement count.
func TestFindInsideTheBucketIssuesNoUpdate(t *testing.T) {
	db := migratedDB(t, "geo_ret_find_no_update")
	reg := repository.NewRegister(db)
	ctx := context.Background()
	a := street("noupdate")
	id, err := reg.Register(ctx, a)
	require.NoError(t, err)

	updates := countSQL(t, db, "UPDATE")
	selects := countSQL(t, db, "SELECT")
	for range 3 {
		_, err = reg.Find(ctx, id)
		require.NoError(t, err)
	}
	assert.Zero(t, updates.Load(), "a Find inside the day bucket issues no UPDATE")
	assert.EqualValues(t, 3, selects.Load(), "one SELECT per Find and nothing else")

	ago(t, db, a.Street, "3 days")
	updates.Store(0) // the line above is the test's own UPDATE
	_, err = reg.Find(ctx, id)
	require.NoError(t, err)
	assert.EqualValues(t, 1, updates.Load(), "a Find outside the bucket touches the row once")
}

// A prune batch redacts its audit copies with one statement however many addresses it deletes
// (it used to be one audit.redact_subject call, and one scan of the audit table, per address).
func TestPruneRedactsAWholeBatchInOneStatement(t *testing.T) {
	db := migratedDB(t, "geo_ret_batch_redact")
	ctx := context.Background()
	reg := repository.NewRegister(db, repository.WithRetention(30*24*time.Hour), repository.WithPruneBatch(10))
	const total = 25
	for i := range total {
		a := street(string(rune('a' + i)))
		_, err := reg.Register(ctx, a)
		require.NoError(t, err)
		ago(t, db, a.Street, "40 days")
	}
	redactions := countSQL(t, db, "redact_subject")
	deletes := countSQL(t, db, "DELETE FROM addresses")

	n, err := reg.Prune(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, total, n)
	assert.EqualValues(t, 3, deletes.Load(), "batches of 10, 10 and 5")
	assert.EqualValues(t, 3, redactions.Load(), "one redaction per batch, not one per address (25)")

	n, err = reg.Prune(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.EqualValues(t, 3, redactions.Load(), "an empty batch redacts nothing and does not call the function")

	var redacted, carriers int
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'addresses' AND original_data ->> 'redacted' = 'true' AND action = 'D'`).Scan(&redacted).Error)
	assert.Equal(t, total, redacted)
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'addresses' AND (original_data::text LIKE '%Retention%' OR new_data::text LIKE '%Retention%' OR query LIKE '%Retention%')`).Scan(&carriers).Error)
	assert.Zero(t, carriers, "every street is gone from the audit table")
}

// snapshotAudit is the whole audit table as JSON, in a stable order.
func snapshotAudit(t *testing.T, tx *gorm.DB) string {
	t.Helper()
	var s string
	require.NoError(t, tx.Raw(`SELECT COALESCE(jsonb_agg(to_jsonb(a) ORDER BY a.action_tstamp_clk)::text, '[]') FROM audit.logged_actions a`).Scan(&s).Error)
	return s
}

// audit.redact_subjects changes exactly the rows, and to exactly the content, that the same
// subjects redacted one by one with audit.redact_subject do.
func TestBatchRedactionEqualsRedactingOneByOne(t *testing.T) {
	db := migratedDB(t, "geo_ret_batch_equals_single")
	ctx := context.Background()
	reg := repository.NewRegister(db)
	var ids []string
	for _, n := range []string{"one", "two", "three", "four"} {
		id, err := reg.Register(ctx, street(n))
		require.NoError(t, err)
		ids = append(ids, id)
	}
	// More audit rows for two of them: an update (old and new copies) and a delete.
	require.NoError(t, db.Exec(`UPDATE addresses SET city = 'Bonn' WHERE street = 'Retention one'`).Error)
	require.NoError(t, db.Exec(`DELETE FROM addresses WHERE street = 'Retention two'`).Error)
	subjects := ids[:3] // "four" stays unredacted
	tombstones := []string{"erased-1", "erased-2", "erased-3"}

	run := func(redact func(tx *gorm.DB)) string {
		var snap string
		tx := db.Begin()
		require.NoError(t, tx.Error)
		redact(tx)
		snap = snapshotAudit(t, tx)
		require.NoError(t, tx.Rollback().Error)
		return snap
	}
	before := run(func(*gorm.DB) {})
	single := run(func(tx *gorm.DB) {
		for i, s := range subjects {
			require.NoError(t, tx.Raw(erasure.AuditRedactSQL, s, tombstones[i]).Scan(new(int64)).Error)
		}
	})
	var rows int64
	batch := run(func(tx *gorm.DB) {
		require.NoError(t, tx.Raw(`SELECT audit.redact_subjects(?::text[], ?::text[])`,
			"{"+strings.Join(subjects, ",")+"}", "{"+strings.Join(tombstones, ",")+"}").Scan(&rows).Error)
	})
	require.NotEqual(t, before, single, "the fixture redacts something")
	assert.Equal(t, single, batch, "the same rows are redacted to the same content")
	assert.EqualValues(t, 5, rows, "the inserts of three, the update of one and the delete of another")
}

func TestBatchRedactionRefusesBadInput(t *testing.T) {
	db := migratedDB(t, "geo_ret_batch_bad_input")
	for name, sql := range map[string]string{
		"a blank subject":         `SELECT audit.redact_subjects(ARRAY['a', ''], ARRAY['erased-1', 'erased-2'])`,
		"a null subject":          `SELECT audit.redact_subjects(ARRAY['a', NULL], ARRAY['erased-1', 'erased-2'])`,
		"a tombstone by accident": `SELECT audit.redact_subjects(ARRAY['a'], ARRAY['b'])`,
		"a null tombstone":        `SELECT audit.redact_subjects(ARRAY['a'], ARRAY[NULL])`,
		"arrays of two lengths":   `SELECT audit.redact_subjects(ARRAY['a', 'b'], ARRAY['erased-1'])`,
		"null arrays":             `SELECT audit.redact_subjects(NULL, NULL)`,
	} {
		t.Run(name, func(t *testing.T) {
			assert.Error(t, db.Exec(sql).Error)
		})
	}
	assert.NoError(t, db.Exec(`SELECT audit.redact_subjects(ARRAY[]::text[], ARRAY[]::text[])`).Error, "an empty batch does nothing")
}

func readMigration(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../infrastructure/postgres/migrations/" + name)
	require.NoError(t, err)
	return string(b)
}

// The batch function carries its own copy of the whitelist: it must be the one of the single
// function, in the newest migration that redefines both (000010), and 000009 still holds the one
// of 000008 (the register only) that the down file of 000010 puts back.
func TestBatchRedactionWhitelistIsTheOneOfTheSingleFunction(t *testing.T) {
	cfg := regexp.MustCompile(`(?s)\$cfg\$(.*?)\$cfg\$`)
	all := func(name string) []string {
		var out []string
		for _, m := range cfg.FindAllStringSubmatch(readMigration(t, name), -1) {
			out = append(out, m[1])
		}
		return out
	}
	assert.Equal(t, all("000008_audit_redact_subject.up.sql"), all("000009_audit_redact_subjects.up.sql"))
	both := all("000010_stored_records_retention.up.sql")
	require.Len(t, both, 2, "redact_subject and redact_subjects")
	assert.Equal(t, both[0], both[1])
	assert.Equal(t, all("000008_audit_redact_subject.up.sql"), all("000010_stored_records_retention.down.sql")[:1])
	assert.Equal(t, all("000009_audit_redact_subjects.up.sql"), all("000010_stored_records_retention.down.sql")[1:])
}
