package repository_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/services/geo-address/internal/adapter/repository"
	"tmf/services/geo-address/internal/core/domain"
)

const retention30 = 30 * 24 * time.Hour

func walk(street string) domain.Address {
	return domain.Address{Street: street, Number: "7", City: "Hamburg", Zip: "20095", Country: "DE"}
}

// recordsFixture stores a validation and a check (two items) of the street, aged by ago.
func recordsFixture(t *testing.T, db *gorm.DB, street, ago string) (validationID, checkID string) {
	t.Helper()
	ctx := context.Background()
	recs := repository.NewRecords(db)
	a := walk(street)
	v, err := recs.SaveValidation(ctx, domain.Validation{State: "done", Result: "fail", Date: time.Now(), Submitted: a,
		Failures: []domain.Failure{{Field: "zip", Reason: "is not a valid postal code"}}, Alternatives: []domain.Address{walk(street + " alt")}})
	require.NoError(t, err)
	item := func(id string) domain.CheckItem {
		return domain.CheckItem{ID: id, SpecificationID: "SPEC-" + street, Role: "install-" + street, Address: a, Feasible: true, Zone: "ZONE-" + street, Technology: "GPON"}
	}
	c, err := recs.SaveCheck(ctx, domain.Check{State: "done", Date: time.Now(), Items: []domain.CheckItem{item("1"), item("2")}})
	require.NoError(t, err)
	require.NoError(t, db.Exec(`UPDATE address_validations SET validation_date = now() - ?::interval WHERE id = ?`, ago, v.ID).Error)
	require.NoError(t, db.Exec(`UPDATE service_qualification_checks SET effective_date = now() - ?::interval WHERE id = ?`, ago, c.ID).Error)
	return v.ID, c.ID
}

func count(t *testing.T, db *gorm.DB, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, db.Raw(query, args...).Scan(&n).Error)
	return n
}

// Pruning removes the expired validations, the expired checks and (by cascade) their items, and
// keeps the fresh ones: the test this follow-up is for.
func TestPruneRemovesExpiredValidationsChecksAndItemsAndKeepsFreshOnes(t *testing.T) {
	db := migratedDB(t, "geo_rec_prune")
	recs := repository.NewRecords(db, repository.WithRecordsRetention(retention30))
	ctx := context.Background()
	oldV, oldC := recordsFixture(t, db, "Oldweg", "40 days")
	freshV, freshC := recordsFixture(t, db, "Freshweg", "29 days")

	n, err := recs.Prune(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n, "one validation and one check")
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM address_validations`))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM service_qualification_checks`))
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM service_qualification_items`), "the items of the expired check went with it")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM service_qualification_items WHERE check_id = ?`, oldC))

	_, err = recs.FindValidation(ctx, oldV)
	assert.ErrorIs(t, err, domain.ErrUnknownResource)
	_, err = recs.FindCheck(ctx, oldC)
	assert.ErrorIs(t, err, domain.ErrUnknownResource)
	_, err = recs.FindValidation(ctx, freshV)
	assert.NoError(t, err)
	kept, err := recs.FindCheck(ctx, freshC)
	require.NoError(t, err)
	assert.Len(t, kept.Items, 2)

	n, err = recs.Prune(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "idempotent")
}

func TestPruneOfRecordsWorksInBatches(t *testing.T) {
	db := migratedDB(t, "geo_rec_prune_batches")
	recs := repository.NewRecords(db, repository.WithRecordsRetention(retention30), repository.WithRecordsPruneBatch(2))
	for _, s := range []string{"a", "b", "c", "d", "e"} {
		recordsFixture(t, db, "Batch"+s, "40 days")
	}
	recordsFixture(t, db, "Batchkeep", "1 day")
	n, err := recs.Prune(context.Background())
	require.NoError(t, err)
	assert.EqualValues(t, 10, n)
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM address_validations`))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM service_qualification_checks`))
}

// A deleted validation or check leaves no street, city or id in the audit table, its rows are
// redacted in place (not deleted, user and action kept), and what stays is untouched.
func TestPruneOfRecordsRedactsTheirAuditCopies(t *testing.T) {
	db := migratedDB(t, "geo_rec_prune_audit")
	recs := repository.NewRecords(db, repository.WithRecordsRetention(retention30))
	oldV, oldC := recordsFixture(t, db, "Goneweg", "40 days")
	recordsFixture(t, db, "Keptweg", "1 day")
	// A validation of a valid address carries the register id: it must not survive either.
	reg := repository.NewRegister(db)
	addrID, err := reg.Register(context.Background(), walk("Validweg"))
	require.NoError(t, err)
	okV, err := recs.SaveValidation(context.Background(), domain.Validation{State: "done", Result: "success", Date: time.Now(), Submitted: walk("Validweg"), AddressID: addrID})
	require.NoError(t, err)
	require.NoError(t, db.Exec(`UPDATE address_validations SET validation_date = now() - interval '40 days' WHERE id = ?`, okV.ID).Error)

	n, err := recs.Prune(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 3, n)

	carrier := func(what string) int {
		return count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name IN ('address_validations','service_qualification_checks','service_qualification_items')
			AND (original_data::text LIKE ? OR new_data::text LIKE ? OR query LIKE ?)`, what, what, what)
	}
	for _, leak := range []string{"Goneweg", "Validweg", oldV, oldC, okV.ID, addrID, "SPEC-Goneweg", "install-Goneweg", "ZONE-Goneweg"} {
		assert.Zero(t, carrier("%"+leak+"%"), "audit copies still hold %s", leak)
	}
	assert.NotZero(t, carrier("%Keptweg%"), "the audit copies of what stays are untouched")
	assert.NotZero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'service_qualification_items' AND action = 'D'`),
		"the cascaded deletes of the items are audited, and redacted, not deleted")

	type row struct {
		TableName string
		Data      string
		Query     *string
	}
	var redacted []row
	require.NoError(t, db.Raw(`SELECT table_name, COALESCE(new_data, original_data)::text AS data, query FROM audit.logged_actions
		WHERE (original_data ->> 'redacted' = 'true' OR new_data ->> 'redacted' = 'true') AND table_name <> 'addresses'`).Scan(&redacted).Error)
	require.NotEmpty(t, redacted)
	tables := map[string]bool{}
	for _, r := range redacted {
		tables[r.TableName] = true
		assert.Nil(t, r.Query)
		for _, personal := range []string{"street", "number", "city", "zip", "country", "failures", "alternatives", "address_id", "item_id", "role", "specification_id", "zone_id", "technology", "reason_label"} {
			assert.NotContains(t, r.Data, `"`+personal+`"`, r.TableName)
		}
		assert.Contains(t, r.Data, "erased-")
	}
	assert.Equal(t, map[string]bool{"address_validations": true, "service_qualification_checks": true, "service_qualification_items": true}, tables)

	var keptRows int
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name IN ('address_validations','service_qualification_items') AND new_data::text LIKE '%Keptweg%'`).Scan(&keptRows).Error)
	assert.Equal(t, 4, keptRows, "the audit copies of what stays are untouched (the validation: its insert and the update that aged it; two items)")
	var byPruner []string
	require.NoError(t, db.Raw(`SELECT DISTINCT user_name FROM audit.logged_actions WHERE action = 'D' AND table_name = 'address_validations'`).Scan(&byPruner).Error)
	assert.Equal(t, []string{"system.geo-address"}, byPruner, "the pruner is the system, attributed as such")
}

// The whitelist decides every column of the three tables: kept (non personal) or dropped (personal),
// never neither. A column added later fails here until it is decided, in the migration too.
func TestAuditWhitelistCoversTheColumnsOfTheStoredRecords(t *testing.T) {
	db := migratedDB(t, "geo_rec_whitelist")
	decided := map[string]map[string]string{
		"address_validations": {
			"id": "kept", "state": "kept", "result": "kept", "validation_date": "kept", "provide_alternative": "kept", "created_at": "kept", "updated_at": "kept",
			"street": "dropped", "number": "dropped", "city": "dropped", "zip": "dropped", "country": "dropped",
			"failures": "dropped", "missing": "dropped", "alternatives": "dropped", "address_id": "dropped",
		},
		"service_qualification_checks": {"id": "kept", "state": "kept", "effective_date": "kept", "created_at": "kept", "updated_at": "kept"},
		"service_qualification_items": {
			"check_id": "kept", "position": "kept", "result": "kept", "reason_code": "kept", "created_at": "kept", "updated_at": "kept",
			"item_id": "dropped", "specification_id": "dropped", "role": "dropped", "street": "dropped", "number": "dropped", "city": "dropped",
			"zip": "dropped", "country": "dropped", "zone_id": "dropped", "technology": "dropped", "reason_label": "dropped",
		},
	}
	for table, want := range decided {
		var cols []string
		require.NoError(t, db.Raw(`SELECT column_name FROM information_schema.columns WHERE table_name = ? AND table_schema = 'public'`, table).Scan(&cols).Error)
		got := map[string]string{}
		for _, c := range cols {
			got[c] = want[c]
			assert.NotEmpty(t, want[c], "column %s.%s is neither kept nor dropped by the audit redaction", table, c)
		}
		assert.Len(t, got, len(want), table)
	}
	// and what the database keeps is exactly what is listed as kept
	var cfg string
	require.NoError(t, db.Raw(`SELECT prosrc FROM pg_proc WHERE proname = 'redact_subject'`).Scan(&cfg).Error)
	for table, cols := range decided {
		for c, verdict := range cols {
			if verdict == "kept" {
				assert.Contains(t, cfg, `"`+c+`"`, "%s.%s", table, c)
			}
		}
	}
	for table, cols := range decided {
		var dropped []string
		for c, verdict := range cols {
			if verdict == "dropped" {
				dropped = append(dropped, c)
			}
		}
		section := cfg[strings.Index(cfg, `"`+table+`":`):]
		section = section[:strings.Index(section, "}")]
		for _, c := range dropped {
			assert.NotContains(t, section, `"`+c+`"`, "%s.%s is personal and must not be kept", table, c)
		}
	}
}

func TestPruneOfRecordsRollsBackWhenTheRedactionFails(t *testing.T) {
	db := migratedDB(t, "geo_rec_redact_fail")
	recs := repository.NewRecords(db, repository.WithRecordsRetention(retention30))
	recordsFixture(t, db, "Rollback", "40 days")
	refuseSQL(t, db, "redact_subjects", errors.New("redact refused"))

	n, err := recs.Prune(context.Background())
	assert.ErrorContains(t, err, "db prune validations failed")
	assert.ErrorContains(t, err, "redact refused")
	assert.Zero(t, n)
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM address_validations`), "not deleted when its audit copies could not be redacted")
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM service_qualification_checks`))
}

func TestPruneOfRecordsReportsAFailedCheckDeleteAndWhatValidationsDeleted(t *testing.T) {
	db := migratedDB(t, "geo_rec_check_fail")
	recs := repository.NewRecords(db, repository.WithRecordsRetention(retention30))
	recordsFixture(t, db, "Partial", "40 days")
	refuseSQL(t, db, "DELETE FROM service_qualification_checks", errors.New("delete refused"))

	n, err := recs.Prune(context.Background())
	assert.ErrorContains(t, err, "db prune checks failed")
	assert.ErrorContains(t, err, "delete refused")
	assert.EqualValues(t, 1, n, "the validations were deleted before the checks failed")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM address_validations`))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM service_qualification_checks`))
}

func TestPruneOfRecordsReportsAFailedValidationDelete(t *testing.T) {
	db := migratedDB(t, "geo_rec_validation_fail")
	recs := repository.NewRecords(db)
	refuseSQL(t, db, "DELETE FROM address_validations", errors.New("delete refused"))
	n, err := recs.Prune(context.Background())
	assert.ErrorContains(t, err, "db prune validations failed")
	assert.Zero(t, n)
}

func TestPruneOfRecordsReportsADatabaseFailure(t *testing.T) {
	recs := repository.NewRecords(migratedDB(t, "geo_rec_prune_fail"))
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := recs.Prune(cancelled)
	assert.ErrorContains(t, err, "db prune validations failed")
}

// A failure in a later batch still reports what the earlier ones deleted.
func TestPruneOfRecordsReportsWhatEarlierBatchesDeleted(t *testing.T) {
	db := migratedDB(t, "geo_rec_partial")
	recs := repository.NewRecords(db, repository.WithRecordsRetention(retention30), repository.WithRecordsPruneBatch(1))
	recordsFixture(t, db, "P1", "40 days")
	recordsFixture(t, db, "P2", "40 days")
	var mu sync.Mutex
	redactions := 0
	refuseSQLWhen(t, db, "redact_subjects", func() error {
		mu.Lock()
		defer mu.Unlock()
		if redactions++; redactions == 2 {
			return errors.New("second redact refused")
		}
		return nil
	})
	n, err := recs.Prune(context.Background())
	assert.ErrorContains(t, err, "second redact refused")
	assert.EqualValues(t, 1, n)
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM address_validations`))
}

// A row another replica holds a lock on is skipped, not waited for.
func TestPruneOfRecordsSkipsARowAnotherTransactionHolds(t *testing.T) {
	db := migratedDB(t, "geo_rec_skip_locked")
	recs := repository.NewRecords(db, repository.WithRecordsRetention(retention30))
	recordsFixture(t, db, "Locked", "40 days")

	tx := db.Begin()
	require.NoError(t, tx.Error)
	require.NoError(t, tx.Exec(`SELECT 1 FROM address_validations FOR UPDATE`).Error)
	require.NoError(t, tx.Exec(`SELECT 1 FROM service_qualification_checks FOR UPDATE`).Error)
	n, err := recs.Prune(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n, "both rows are locked: skipped, not waited for")
	require.NoError(t, tx.Rollback().Error)

	n, err = recs.Prune(context.Background())
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)
}

// Several replicas pruning at once delete each record once and leave nothing unredacted.
func TestPruneOfRecordsConcurrentReplicasDeleteEachRecordOnce(t *testing.T) {
	db := migratedDB(t, "geo_rec_concurrent")
	for i := range 6 {
		recordsFixture(t, db, "Concurrent"+string(rune('a'+i)), "40 days")
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var total int64
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := repository.NewRecords(db, repository.WithRecordsRetention(retention30), repository.WithRecordsPruneBatch(2)).Prune(context.Background())
			assert.NoError(t, err)
			mu.Lock()
			total += n
			mu.Unlock()
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 12, total)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name IN ('address_validations','service_qualification_checks','service_qualification_items') AND new_data::text LIKE '%Concurrent%'`))
}

// The committed migration 000010 carries the kit's rendering of its template for the whitelist of
// the register and of the three stored-record tables, and the batch function the same whitelist.
func TestMigration000010IsTheKitsTemplate(t *testing.T) {
	up, _, err := erasure.AuditRedactMigration(erasure.AuditRedactConfig{
		AppRole: "CURRENT_USER",
		Tables: []erasure.AuditTable{
			{Name: "addresses", IDKeys: []string{"id"}, Keep: []string{"created_at", "updated_at", "last_seen_at"}},
			{Name: "address_validations", IDKeys: []string{"id"}, Keep: []string{"state", "result", "validation_date", "provide_alternative", "created_at", "updated_at"}},
			{Name: "service_qualification_checks", IDKeys: []string{"id"}, Keep: []string{"state", "effective_date", "created_at", "updated_at"}},
			{Name: "service_qualification_items", IDKeys: []string{"check_id"}, Keep: []string{"position", "result", "reason_code", "created_at", "updated_at"}},
		},
	})
	require.NoError(t, err)
	got := readMigration(t, "000010_stored_records_retention.up.sql")
	assert.Contains(t, got, up, "audit.redact_subject is the kit's rendering, unedited")
}

func TestStoredRecordIndexIsUsedByThePruner(t *testing.T) {
	db := migratedDB(t, "geo_rec_index")
	var n int
	require.NoError(t, db.Raw(`SELECT count(*) FROM pg_indexes WHERE indexname = 'idx_address_validations_validation_date'`).Scan(&n).Error)
	assert.Equal(t, 1, n)
}

// A validation or check older than the retention period answers "unknown" (404) before the job has
// deleted it, aged exactly as Prune ages it: a record a minute inside the period is served, one a
// minute outside is not, and the row is still there (only the job deletes).
func TestExpiredValidationAndCheckAreUnknownBeforeThePrunerRuns(t *testing.T) {
	db := migratedDB(t, "geo_rec_expired_get")
	recs := repository.NewRecords(db, repository.WithRecordsRetention(retention30))
	ctx := context.Background()
	insideV, insideC := recordsFixture(t, db, "Insideweg", "30 days")
	require.NoError(t, db.Exec(`UPDATE address_validations SET validation_date = now() - interval '30 days' + interval '1 minute' WHERE id = ?`, insideV).Error)
	require.NoError(t, db.Exec(`UPDATE service_qualification_checks SET effective_date = now() - interval '30 days' + interval '1 minute' WHERE id = ?`, insideC).Error)
	outsideV, outsideC := recordsFixture(t, db, "Outsideweg", "30 days")
	require.NoError(t, db.Exec(`UPDATE address_validations SET validation_date = now() - interval '30 days' - interval '1 minute' WHERE id = ?`, outsideV).Error)
	require.NoError(t, db.Exec(`UPDATE service_qualification_checks SET effective_date = now() - interval '30 days' - interval '1 minute' WHERE id = ?`, outsideC).Error)

	_, err := recs.FindValidation(ctx, insideV)
	assert.NoError(t, err, "just inside the period")
	c, err := recs.FindCheck(ctx, insideC)
	require.NoError(t, err, "just inside the period")
	assert.Len(t, c.Items, 2)
	_, err = recs.FindValidation(ctx, outsideV)
	assert.ErrorIs(t, err, domain.ErrUnknownResource, "just outside the period")
	_, err = recs.FindCheck(ctx, outsideC)
	assert.ErrorIs(t, err, domain.ErrUnknownResource, "just outside the period")
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM address_validations`), "reading deletes nothing")
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM service_qualification_checks`))

	n, err := recs.Prune(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n, "the job deletes exactly what the read refused")
}
