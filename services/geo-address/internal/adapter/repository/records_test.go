package repository_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/geo-address/internal/adapter/repository"
	"tmf/services/geo-address/internal/core/domain"
)

// t0 is "now" at process start, whole seconds so it round-trips through timestamptz. A fixed
// date would age past the 365-day retention and make every saved record read back as unknown.
var t0 = time.Now().UTC().Truncate(time.Second)

func checkOf(date time.Time, items ...domain.CheckItem) domain.Check {
	return domain.Check{State: "done", Date: date, Items: items}
}

func qualified(spec string) domain.CheckItem {
	return domain.CheckItem{ID: "i-" + spec, SpecificationID: spec, Role: "installationAddress", Address: berlin,
		Feasible: true, Zone: "ZONE_A", Technology: "GPON"}
}

func refused(spec string) domain.CheckItem {
	return domain.CheckItem{ID: "i-" + spec, SpecificationID: spec, Address: berlin,
		Reason: domain.ReasonTechnologyUnavailable, Label: "no"}
}

func TestSaveAndFindACheck(t *testing.T) {
	recs := repository.NewRecords(migratedDB(t, "geo_records_check"))
	ctx := context.Background()
	in := checkOf(t0, qualified("CFS_HSI"), refused("CFS_DSL"), domain.CheckItem{Address: domain.Address{Street: "x", City: "y"}})

	saved, err := recs.SaveCheck(ctx, in)
	require.NoError(t, err)
	assert.True(t, domain.IsResourceID(saved.ID))
	for _, part := range []string{"Main", "Berlin", "CFS"} {
		assert.NotContains(t, saved.ID, part)
	}
	other, err := recs.SaveCheck(ctx, in)
	require.NoError(t, err)
	assert.NotEqual(t, saved.ID, other.ID, "every check is a new resource")

	got, err := recs.FindCheck(ctx, saved.ID)
	require.NoError(t, err)
	assert.Equal(t, saved, got, "items come back in request order, as saved")
}

func TestSaveACheckWithoutItemsStoresTheCheck(t *testing.T) {
	recs := repository.NewRecords(migratedDB(t, "geo_records_empty"))
	saved, err := recs.SaveCheck(context.Background(), checkOf(t0))
	require.NoError(t, err)
	_, err = recs.FindCheck(context.Background(), saved.ID)
	assert.NoError(t, err)
}

func TestFindCheckUnknown(t *testing.T) {
	recs := repository.NewRecords(migratedDB(t, "geo_records_check_unknown"))
	_, err := recs.FindCheck(context.Background(), domain.NewResourceID())
	assert.ErrorIs(t, err, domain.ErrUnknownResource)
}

// An id that is not a canonical UUID is unknown without a query: the store has no database at
// all, so a query would panic.
func TestFindNonCanonicalIDsNeverTouchTheDatabase(t *testing.T) {
	recs := repository.NewRecords(nil)
	for _, id := range []string{"", "nope", "00000000-0000-4000-8000-00000000000G", strings.Repeat("a", 5000)} {
		_, err := recs.FindCheck(context.Background(), id)
		assert.ErrorIs(t, err, domain.ErrUnknownResource)
		_, err = recs.FindValidation(context.Background(), id)
		assert.ErrorIs(t, err, domain.ErrUnknownResource)
	}
}

func TestSaveAndFindValidations(t *testing.T) {
	db := migratedDB(t, "geo_records_validation")
	recs := repository.NewRecords(db)
	ctx := context.Background()

	addrID, err := repository.NewRegister(db).Register(ctx, berlin)
	require.NoError(t, err)
	ok, err := recs.SaveValidation(ctx, domain.Validation{State: "done", Result: "success", Date: t0, Submitted: berlin, AddressID: addrID})
	require.NoError(t, err)
	assert.True(t, domain.IsResourceID(ok.ID))
	assert.NotEqual(t, addrID, ok.ID)
	got, err := recs.FindValidation(ctx, ok.ID)
	require.NoError(t, err)
	assert.Equal(t, ok, got)

	long := strings.Repeat("ü", 500)
	bad := domain.Validation{State: "done", Result: "fail", Date: t0, Submitted: domain.Address{Street: long, City: "", Zip: "!"},
		Failures: []domain.Failure{{Field: "street", Reason: "is too long"}, {Field: "city", Reason: "is required"}}}
	saved, err := recs.SaveValidation(ctx, bad)
	require.NoError(t, err)
	got, err = recs.FindValidation(ctx, saved.ID)
	require.NoError(t, err)
	bad.ID = saved.ID
	assert.Equal(t, bad, got, "a failed validation keeps its failures, even for an address longer than a register row allows")
	assert.Empty(t, got.AddressID)

	_, err = recs.FindValidation(ctx, domain.NewResourceID())
	assert.ErrorIs(t, err, domain.ErrUnknownResource)
}

func TestSaveAndFindAPartialValidation(t *testing.T) {
	recs := repository.NewRecords(migratedDB(t, "geo_records_partial"))
	ctx := context.Background()
	submitted := domain.Address{Street: "Main St", City: "Berlin", Zip: "10115", Country: "DE"}
	for name, v := range map[string]domain.Validation{
		"missing only": {State: "done", Result: "partial", Date: t0, Submitted: submitted, Missing: []domain.Failure{domain.MissingNumber}},
		"with alternatives": {State: "done", Result: "partial", Date: t0, Submitted: submitted, Missing: []domain.Failure{domain.MissingNumber},
			ProvideAlternative: true,
			Alternatives:       []domain.Address{{Street: "Main St", Number: "1", City: "Berlin", Zip: "10115", Country: "DE"}, {Street: "Main St", Number: "2", City: "Berlin", Zip: "10115", Country: "DE"}}},
		"asked for, none left": {State: "done", Result: "partial", Date: t0, Submitted: submitted, Missing: []domain.Failure{domain.MissingNumber}, ProvideAlternative: true},
	} {
		t.Run(name, func(t *testing.T) {
			saved, err := recs.SaveValidation(ctx, v)
			require.NoError(t, err)
			got, err := recs.FindValidation(ctx, saved.ID)
			require.NoError(t, err)
			assert.Equal(t, saved, got, "missing fields and alternatives survive the store, in order")
		})
	}
}

// A result and an address id that disagree are refused by the schema.
func TestValidationSchemaRefusesInconsistentRows(t *testing.T) {
	recs := repository.NewRecords(migratedDB(t, "geo_records_validation_check"))
	_, err := recs.SaveValidation(context.Background(), domain.Validation{State: "done", Result: "success", Date: t0, Submitted: berlin})
	assert.Error(t, err, "success needs a register id")
	_, err = recs.SaveValidation(context.Background(), domain.Validation{State: "done", Result: "fail", Date: t0, Submitted: berlin, AddressID: domain.NewAddressID()})
	assert.Error(t, err, "fail has none")
	_, err = recs.SaveValidation(context.Background(), domain.Validation{State: "done", Result: "partial", Date: t0, Submitted: berlin, AddressID: domain.NewAddressID()})
	assert.Error(t, err, "partial has none")
	_, err = recs.SaveValidation(context.Background(), domain.Validation{State: "done", Result: "maybe", Date: t0, Submitted: berlin})
	assert.Error(t, err)
}

func TestFindValidationWithStoredFailuresOfTheWrongShape(t *testing.T) {
	db := migratedDB(t, "geo_records_validation_shape")
	id := domain.NewResourceID()
	require.NoError(t, db.Exec(`INSERT INTO address_validations (id, state, result, validation_date, street, city, failures)
		VALUES (?, 'done', 'fail', now(), 's', 'c', '{"a":1}')`, id).Error)
	_, err := repository.NewRecords(db).FindValidation(context.Background(), id)
	assert.ErrorContains(t, err, "decode stored failures")

	for column, what := range map[string]string{"missing": "missing fields", "alternatives": "alternatives"} {
		id := domain.NewResourceID()
		require.NoError(t, db.Exec(`INSERT INTO address_validations (id, state, result, validation_date, street, city, `+column+`)
			VALUES (?, 'done', 'fail', now(), 's', 'c', '{"a":1}')`, id).Error)
		_, err := repository.NewRecords(db).FindValidation(context.Background(), id)
		assert.ErrorContains(t, err, "decode stored "+what)
	}
}

func TestListChecks(t *testing.T) {
	recs := repository.NewRecords(migratedDB(t, "geo_records_list"))
	ctx := context.Background()
	save := func(c domain.Check) domain.Check {
		out, err := recs.SaveCheck(ctx, c)
		require.NoError(t, err)
		return out
	}
	oldest := save(checkOf(t0, qualified("CFS_HSI")))
	middle := save(checkOf(t0.Add(time.Hour), qualified("CFS_DSL"), refused("CFS_HSI")))
	newest := save(checkOf(t0.Add(2*time.Hour), refused("CFS_DSL")))
	empty := save(checkOf(t0.Add(-time.Hour)))

	ids := func(f domain.CheckFilter) ([]string, int) {
		got, total, err := recs.ListChecks(ctx, f)
		require.NoError(t, err)
		out := make([]string, len(got))
		for i, c := range got {
			out[i] = c.ID
		}
		return out, total
	}

	all, total := ids(domain.CheckFilter{Limit: 10})
	assert.Equal(t, []string{newest.ID, middle.ID, oldest.ID, empty.ID}, all, "newest first")
	assert.Equal(t, 4, total)

	got, _, err := recs.ListChecks(ctx, domain.CheckFilter{Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, []domain.Check{newest, middle, oldest, empty}, got, "the page carries the items")

	page, total := ids(domain.CheckFilter{Limit: 2, Offset: 1})
	assert.Equal(t, []string{middle.ID, oldest.ID}, page)
	assert.Equal(t, 4, total, "the total ignores paging")
	past, total := ids(domain.CheckFilter{Limit: 2, Offset: 50})
	assert.Empty(t, past)
	assert.Equal(t, 4, total)

	bySpec, total := ids(domain.CheckFilter{SpecificationID: "CFS_HSI", Limit: 10})
	assert.Equal(t, []string{middle.ID, oldest.ID}, bySpec)
	assert.Equal(t, 2, total)
	byResult, _ := ids(domain.CheckFilter{Result: "unqualified", Limit: 10})
	assert.Equal(t, []string{newest.ID, middle.ID}, byResult)
	// Both filters hold for one item: "middle" has CFS_HSI only as unqualified, CFS_DSL as qualified.
	both, total := ids(domain.CheckFilter{SpecificationID: "CFS_HSI", Result: "qualified", Limit: 10})
	assert.Equal(t, []string{oldest.ID}, both)
	assert.Equal(t, 1, total)
	none, total := ids(domain.CheckFilter{SpecificationID: "NOPE", Limit: 10})
	assert.Empty(t, none)
	assert.Zero(t, total)
}

func TestStoredRecordsAreAudited(t *testing.T) {
	db := migratedDB(t, "geo_records_audit")
	recs := repository.NewRecords(db)
	ctx := context.Background()
	_, err := recs.SaveCheck(ctx, checkOf(t0, qualified("CFS_HSI")))
	require.NoError(t, err)
	_, err = recs.SaveValidation(ctx, domain.Validation{State: "done", Result: "fail", Date: t0, Submitted: berlin, Failures: []domain.Failure{{Field: "zip", Reason: "x"}}})
	require.NoError(t, err)
	for table, want := range map[string]int{"service_qualification_checks": 1, "service_qualification_items": 1, "address_validations": 1} {
		var users []string
		require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = ? AND action = 'I'`, table).Scan(&users).Error)
		require.Len(t, users, want, table)
		assert.Equal(t, "system.geo-address", users[0], "attributed to the service, not the connection user")
	}
}

// Deleting a check removes its items (the retention task will rely on it).
func TestDeletingACheckRemovesItsItems(t *testing.T) {
	db := migratedDB(t, "geo_records_cascade")
	recs := repository.NewRecords(db)
	saved, err := recs.SaveCheck(context.Background(), checkOf(t0, qualified("CFS_HSI")))
	require.NoError(t, err)
	require.NoError(t, db.Exec(`DELETE FROM service_qualification_checks WHERE id = ?`, saved.ID).Error)
	var n int
	require.NoError(t, db.Raw(`SELECT count(*) FROM service_qualification_items`).Scan(&n).Error)
	assert.Zero(t, n)
}

// The check and its items are one unit: when the items insert fails after the check insert,
// nothing of the check remains.
func TestSaveCheckIsAtomicWhenTheItemsInsertFails(t *testing.T) {
	db := migratedDB(t, "geo_records_atomic")
	recs := repository.NewRecords(db)
	bad := qualified("CFS_HSI")
	bad.Address.Street = "bad\x00street" // NUL is rejected by PostgreSQL text (SQLSTATE 22021) in the items insert only

	_, err := recs.SaveCheck(context.Background(), checkOf(t0, qualified("CFS_DSL"), bad))
	require.Error(t, err)
	for _, table := range []string{"service_qualification_checks", "service_qualification_items"} {
		var n int
		require.NoError(t, db.Raw("SELECT count(*) FROM "+table).Scan(&n).Error)
		assert.Zero(t, n, table)
	}
}

// A failing database is an error that names the operation, never the address or the specification.
func TestRecordsFailuresCarryNoAddress(t *testing.T) {
	db := migratedDB(t, "geo_records_failures")
	require.NoError(t, db.Exec("DROP TABLE service_qualification_items, service_qualification_checks, address_validations").Error)
	recs := repository.NewRecords(db)
	ctx := context.Background()
	a := domain.Address{Street: "Secretstrasse", Number: "7741", City: "Hiddenstadt"}

	_, e1 := recs.SaveCheck(ctx, checkOf(t0, domain.CheckItem{Address: a, SpecificationID: "Secretspec"}))
	_, e2 := recs.SaveValidation(ctx, domain.Validation{State: "done", Result: "fail", Submitted: a})
	_, e3 := recs.FindCheck(ctx, domain.NewResourceID())
	_, e4 := recs.FindValidation(ctx, domain.NewResourceID())
	_, _, e5 := recs.ListChecks(ctx, domain.CheckFilter{SpecificationID: "Secretspec", Limit: 5})
	for name, err := range map[string]error{"save check": e1, "save validation": e2, "find check": e3, "find validation": e4, "list": e5} {
		require.Error(t, err, name)
		for _, leak := range []string{"Secretstrasse", "7741", "Hiddenstadt", "Secretspec"} {
			assert.NotContains(t, err.Error(), leak, name)
		}
	}
}

// The count, the page and the items are separate statements; each failing is its own error.
func TestListChecksFailsWhenTheItemsOrThePageCannotBeRead(t *testing.T) {
	db := migratedDB(t, "geo_records_list_failures")
	recs := repository.NewRecords(db)
	ctx := context.Background()
	saved, err := recs.SaveCheck(ctx, checkOf(t0, qualified("CFS_HSI")))
	require.NoError(t, err)

	require.NoError(t, db.Exec("ALTER TABLE service_qualification_items RENAME TO items_gone").Error)
	_, _, err = recs.ListChecks(ctx, domain.CheckFilter{Limit: 5})
	assert.ErrorContains(t, err, "db load check items failed")
	_, err = recs.FindCheck(ctx, saved.ID)
	assert.ErrorContains(t, err, "db load check items failed")
}

func TestListChecksFailsWhenThePageCannotBeRead(t *testing.T) {
	db := migratedDB(t, "geo_records_page_failure")
	require.NoError(t, db.Exec("ALTER TABLE service_qualification_checks RENAME COLUMN effective_date TO gone").Error)
	// Count only needs the table; the page orders by the missing column.
	_, _, err := repository.NewRecords(db).ListChecks(context.Background(), domain.CheckFilter{Limit: 5})
	assert.ErrorContains(t, err, "db list checks failed")
}
