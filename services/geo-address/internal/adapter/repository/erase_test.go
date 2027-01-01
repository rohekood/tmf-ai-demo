package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/geo-address/internal/adapter/repository"
	"tmf/services/geo-address/internal/core/domain"
)

type seeded struct{ addrID, validationID, failedID, checkID string }

// seedAddress registers the address of the street and stores what names it: a validation with its
// register id, a failed validation of the same typed address (no id) and a check with two items.
func seedAddress(t *testing.T, db *gorm.DB, street string) seeded {
	t.Helper()
	ctx := context.Background()
	a := walk(street)
	id, err := repository.NewRegister(db).Register(ctx, a)
	require.NoError(t, err)
	recs := repository.NewRecords(db)
	ok, err := recs.SaveValidation(ctx, domain.Validation{State: "done", Result: "success", Date: time.Now(), Submitted: a, AddressID: id})
	require.NoError(t, err)
	failed, err := recs.SaveValidation(ctx, domain.Validation{State: "done", Result: "fail", Date: time.Now(), Submitted: a,
		Failures: []domain.Failure{{Field: "zip", Reason: "is not a valid postal code"}}})
	require.NoError(t, err)
	item := func(n string) domain.CheckItem {
		return domain.CheckItem{ID: n, SpecificationID: "SPEC-" + street, Role: "install-" + street, Address: a, Feasible: true, Zone: "ZONE-" + street, Technology: "GPON"}
	}
	c, err := recs.SaveCheck(ctx, domain.Check{State: "done", Date: time.Now(), Items: []domain.CheckItem{item("1"), item("2")}})
	require.NoError(t, err)
	return seeded{addrID: id, validationID: ok.ID, failedID: failed.ID, checkID: c.ID}
}

func TestEraseRemovesTheAddressAndWhatStoresIt(t *testing.T) {
	db := migratedDB(t, "geo_erase")
	ctx := context.Background()
	gone := seedAddress(t, db, "Goneweg")
	kept := seedAddress(t, db, "Keptweg")

	got, err := repository.NewEraser(db).Erase(ctx, gone.addrID)
	require.NoError(t, err)
	assert.Equal(t, domain.Erased{Addresses: 1, Validations: 2, Checks: 1}, got)

	reg := repository.NewRegister(db)
	_, err = reg.Find(ctx, gone.addrID)
	assert.ErrorIs(t, err, domain.ErrUnknownAddress, "404 afterwards")
	recs := repository.NewRecords(db)
	for _, id := range []string{gone.validationID, gone.failedID} {
		_, err = recs.FindValidation(ctx, id)
		assert.ErrorIs(t, err, domain.ErrUnknownResource)
	}
	_, err = recs.FindCheck(ctx, gone.checkID)
	assert.ErrorIs(t, err, domain.ErrUnknownResource)
	assert.Zero(t, count(t, db, `SELECT count(*) FROM service_qualification_items WHERE check_id = ?`, gone.checkID))

	_, err = reg.Find(ctx, kept.addrID)
	assert.NoError(t, err, "another address is untouched")
	_, err = recs.FindValidation(ctx, kept.validationID)
	assert.NoError(t, err)
	_, err = recs.FindCheck(ctx, kept.checkID)
	assert.NoError(t, err)

	// The audit copies hold no street, id or free text of what was erased, and keep the rows.
	carrier := func(what string) int {
		return count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE original_data::text LIKE ? OR new_data::text LIKE ? OR query LIKE ?`, what, what, what)
	}
	for _, leak := range []string{"Goneweg", gone.addrID, gone.validationID, gone.failedID, gone.checkID, "SPEC-Goneweg", "install-Goneweg", "ZONE-Goneweg"} {
		assert.Zero(t, carrier("%"+leak+"%"), "audit copies still hold %s", leak)
	}
	assert.NotZero(t, carrier("%Keptweg%"), "the audit copies of what stays are untouched")
	assert.NotZero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'addresses' AND action = 'D' AND new_data IS NULL AND original_data ->> 'redacted' = 'true'`))

	again, err := repository.NewEraser(db).Erase(ctx, gone.addrID)
	require.NoError(t, err)
	assert.True(t, again.None(), "idempotent: the second erasure deletes nothing")
}

// An address the pruner has not reached yet is erased like any other, and a validation that still
// carries the id of an address no longer in the register goes too.
func TestEraseHandlesAnExpiredAddressAndAnOrphanedValidation(t *testing.T) {
	db := migratedDB(t, "geo_erase_orphan")
	ctx := context.Background()
	s := seedAddress(t, db, "Oldweg")
	require.NoError(t, db.Exec(`UPDATE addresses SET last_seen_at = now() - interval '2 years' WHERE id = ?`, s.addrID).Error)
	got, err := repository.NewEraser(db).Erase(ctx, s.addrID)
	require.NoError(t, err)
	assert.Equal(t, 1, got.Addresses)

	orphan := seedAddress(t, db, "Orphanweg")
	require.NoError(t, db.Exec(`DELETE FROM addresses WHERE id = ?`, orphan.addrID).Error)
	got, err = repository.NewEraser(db).Erase(ctx, orphan.addrID)
	require.NoError(t, err)
	assert.Equal(t, domain.Erased{Validations: 1}, got, "the typed address is unknown without the register row: only the id is followed")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'address_validations' AND (original_data::text LIKE ? OR new_data::text LIKE ?)`,
		"%"+orphan.validationID+"%", "%"+orphan.validationID+"%"))
}

func TestEraseOfAnUnknownOrMalformedIDDeletesNothing(t *testing.T) {
	db := migratedDB(t, "geo_erase_unknown")
	kept := seedAddress(t, db, "Keptweg")
	for _, id := range []string{"", "not-an-id", domain.NewAddressID()} {
		got, err := repository.NewEraser(db).Erase(context.Background(), id)
		require.NoError(t, err)
		assert.True(t, got.None(), id)
	}
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM addresses WHERE id = ?`, kept.addrID))
}

func TestEraseFailureIsWrappedAndRollsBack(t *testing.T) {
	db := migratedDB(t, "geo_erase_fail")
	s := seedAddress(t, db, "Failweg")
	// A deleted item table makes the second statement fail after the address row was deleted.
	require.NoError(t, db.Exec(`DROP TABLE service_qualification_items`).Error)
	_, err := repository.NewEraser(db).Erase(context.Background(), s.addrID)
	require.ErrorContains(t, err, "db erase address failed")
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM addresses WHERE id = ?`, s.addrID), "rolled back")
}

func TestEraseFailsWhenTheAddressDeleteFailsOrTheValidationDeleteFails(t *testing.T) {
	db := migratedDB(t, "geo_erase_fail2")
	s := seedAddress(t, db, "Failweg")
	require.NoError(t, db.Exec(`DROP TABLE address_validations`).Error)
	_, err := repository.NewEraser(db).Erase(context.Background(), s.addrID)
	require.ErrorContains(t, err, "db erase address failed")

	db2 := migratedDB(t, "geo_erase_fail3")
	s2 := seedAddress(t, db2, "Failweg")
	require.NoError(t, db2.Exec(`DELETE FROM addresses WHERE id = ?`, s2.addrID).Error)
	require.NoError(t, db2.Exec(`DROP TABLE address_validations`).Error)
	_, err = repository.NewEraser(db2).Erase(context.Background(), s2.addrID)
	require.ErrorContains(t, err, "db erase address failed")

	db3 := migratedDB(t, "geo_erase_fail4")
	s3 := seedAddress(t, db3, "Failweg")
	require.NoError(t, db3.Exec(`DROP TABLE addresses CASCADE`).Error)
	_, err = repository.NewEraser(db3).Erase(context.Background(), s3.addrID)
	require.ErrorContains(t, err, "db erase address failed")

	db4 := migratedDB(t, "geo_erase_fail5")
	s4 := seedAddress(t, db4, "Failweg")
	require.NoError(t, db4.Exec(`DROP FUNCTION audit.redact_subjects(text[], text[])`).Error)
	_, err = repository.NewEraser(db4).Erase(context.Background(), s4.addrID)
	require.ErrorContains(t, err, "db erase address failed")
}
