package repository_test

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/service-catalog/internal/adapter/repository"
	"tmf/services/service-catalog/internal/core/domain"
)

// The migrations are schema only: a fresh database has no specification, relationship or link.
func TestFreshDatabaseMigratesToAnEmptyCatalog(t *testing.T) {
	db := newEmptyDB(t)
	for _, table := range []string{"service_specifications", "service_specification_relationships", "service_specification_offerings"} {
		assert.Zero(t, count(t, db, `SELECT count(*) FROM `+table), table)
	}
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions`), "no migration wrote an audited row")
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM pg_trigger WHERE tgname = 'audit_trigger' AND tgrelid = 'service_specification_offerings'::regclass`),
		"the links table is audited from the start")
}

// The migrations that used to seed are still there (a database that applied them stores their
// version) and are no-ops: they run on a database in both directions without touching a row
// an operator loaded.
func TestFormerSeedMigrationsAreNoOpsInBothDirections(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	loadReferenceSpecs(t, db)
	before := count(t, db, `SELECT count(*) FROM service_specifications`)
	require.Equal(t, 3, before)

	// 000007 down, 000006 down, 000005 down (drops the links table only), 000004... down to 000002 and 000001.
	require.NoError(t, repository.Steps(url, -2))
	assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM service_specifications`), "000006 down deletes nothing")
	require.NoError(t, repository.Steps(url, -1))
	assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM service_specifications`), "000005 down deletes no specification")
	assert.Equal(t, 4, count(t, db, `SELECT jsonb_array_length(characteristics) FROM service_specifications WHERE id = 'CFS_HSI'`),
		"000005 down does not edit CFS_HSI")
	require.NoError(t, repository.Steps(url, -3)) // 000004, 000003 (drops the audit schema's triggers), 000002
	require.NoError(t, repository.Migrate(url), "and up again")
	assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM service_specifications`))
}

// A database that ran the old seeding migrations (schema at version 7, the seed rows there, some
// edited or deleted by an operator) starts on the new binary with no change: nothing to apply, not
// dirty, every operator row as it was. The operator seed on it overwrites nothing and restores
// only what is missing.
func TestUpgradeFromTheSeedingMigrationsKeepsTheOperatorsData(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)

	// What the old 000002, 000005 and 000006 left behind.
	loadReferenceSpecs(t, db)
	require.NoError(t, db.Exec(`INSERT INTO service_specification_offerings (offering_id, spec_id, position)
		VALUES ('PO_FIBER_1G_BUNDLE', 'CFS_HSI', 0), ('PO_FIBER_SERVICE', 'CFS_HSI', 1), ('PO_WIFI6_ROUTER', 'RFS_CPE', 0)`).Error)
	// An operator edited one and deleted another.
	require.NoError(t, db.Exec(`UPDATE service_specifications SET description = 'edited by an operator' WHERE id = 'RFS_GPON'`).Error)
	require.NoError(t, db.Exec(`DELETE FROM service_specifications WHERE id = 'RFS_CPE'`).Error)
	var version int
	require.NoError(t, db.Raw(`SELECT version FROM schema_migrations`).Scan(&version).Error)
	assert.Equal(t, 7, version)

	require.NoError(t, repository.Migrate(url), "the same schema version: no change, no error")
	var dirty bool
	require.NoError(t, db.Raw(`SELECT dirty FROM schema_migrations`).Scan(&dirty).Error)
	assert.False(t, dirty)
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM service_specifications`))
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM service_specification_offerings`), "the links of the remaining specifications stay (the deleted one took its link with it, as before)")
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM service_specifications WHERE description = 'edited by an operator'`))

	loadReferenceSpecs(t, db)
	assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM service_specifications`), "the deleted one is restored")
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM service_specifications WHERE description = 'edited by an operator'`), "the edit is not overwritten")
}

// A database still behind the seeding migrations (version 4, seeded by the old 000002 and holding
// the old rows) upgrades through 000005 to 000007 with its rows intact: the new files neither
// need nor remove them. The links table 000005 creates starts empty.
func TestUpgradeFromAnOlderVersionKeepsItsRows(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	loadReferenceSpecs(t, db)
	require.NoError(t, repository.Steps(url, -3)) // back to version 4 (the links table is gone)
	var version int
	require.NoError(t, db.Raw(`SELECT version FROM schema_migrations`).Scan(&version).Error)
	require.Equal(t, 4, version)

	require.NoError(t, repository.Migrate(url))
	assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM service_specifications`))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM service_specification_relationships`))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM service_specification_offerings`), "the table is created empty: links are the operator's")
}

// The operator seed loads the three specifications and the CFS_HSI to RFS_GPON relationship, as
// the former migrations did, and running it again changes nothing.
func TestReferenceSpecsSeedLoadsTheBroadbandSpecificationsIdempotently(t *testing.T) {
	db := newEmptyDB(t)
	loadReferenceSpecs(t, db)
	loadReferenceSpecs(t, db)
	repo := repository.NewSpecificationRepo(db)

	cfs, err := repo.Get(context.Background(), "CFS_HSI")
	require.NoError(t, err)
	assert.Equal(t, "High Speed Internet CFS", cfs.Name)
	assert.Equal(t, domain.TypeCFS, cfs.Type)
	assert.Equal(t, domain.StatusActive, cfs.LifecycleStatus)
	assert.Equal(t, "1.0", cfs.Version)
	names := []string{}
	for _, c := range cfs.Characteristics {
		names = append(names, c.Name)
		assert.NotEmpty(t, c.Description)
		assert.Equal(t, "string", c.ValueType)
	}
	assert.Equal(t, []string{"ProfileID", "VlanID", "QoS", "SiteID"}, names)
	assert.Empty(t, cfs.ProductOfferings, "offering links are made by the catalog seed with the real offering ids")
	require.Len(t, cfs.Relationships, 1)
	assert.Equal(t, "RFS_GPON", cfs.Relationships[0].ID)
	assert.Equal(t, domain.RelDependency, cfs.Relationships[0].RelationshipType)

	rfs, err := repo.Get(context.Background(), "RFS_GPON")
	require.NoError(t, err)
	assert.Equal(t, "GPON Port Service", rfs.Name)
	assert.Equal(t, domain.TypeRFS, rfs.Type)
	assert.Equal(t, "OltID", rfs.Characteristics[0].Name)
	assert.Equal(t, "SlotPort", rfs.Characteristics[1].Name)
	assert.Empty(t, rfs.Relationships)

	cpe, err := repo.Get(context.Background(), "RFS_CPE")
	require.NoError(t, err)
	assert.Equal(t, "Customer Premises Equipment Service", cpe.Name)
	assert.Equal(t, domain.TypeRFS, cpe.Type)
	assert.Equal(t, domain.StatusActive, cpe.LifecycleStatus)
	assert.Empty(t, cpe.Relationships)
	require.Len(t, cpe.Characteristics, 1)
	assert.Equal(t, "DeviceModel", cpe.Characteristics[0].Name)

	assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM service_specifications`))
	assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'service_specifications' AND action = 'I'`),
		"the seed is audited, once per row")
}

// oldSeedMigrations is the DML the seeding migrations 000002, 000005 and 000006 ran, verbatim from
// git history. The operator seed must leave the same rows as a database that ran them.
const oldSeedMigrations = "testdata/old_seed_migrations.sql"

// seedRows dumps every column of the seeded rows (last_update and created_at are now() in both: left out), as
// normalised JSON, so a difference in any value shows.
func seedRows(t *testing.T, db *gorm.DB) (specs, relationships string) {
	t.Helper()
	require.NoError(t, db.Raw(`SELECT COALESCE(jsonb_agg(to_jsonb(s) - 'last_update' - 'created_at' ORDER BY id), '[]')::text FROM service_specifications s`).Scan(&specs).Error)
	require.NoError(t, db.Raw(`SELECT COALESCE(jsonb_agg(to_jsonb(r) ORDER BY source_id, position), '[]')::text FROM service_specification_relationships r`).Scan(&relationships).Error)
	return specs, relationships
}

func TestReferenceSpecsSeedEqualsTheRowsTheOldMigrationsInserted(t *testing.T) {
	old := newEmptyDB(t)
	sql, err := os.ReadFile(oldSeedMigrations)
	require.NoError(t, err)
	require.NoError(t, old.Exec(string(sql)).Error)
	oldSpecs, oldRels := seedRows(t, old)
	require.JSONEq(t, `[{"source_id":"CFS_HSI","position":0,"target_id":"RFS_GPON","name":"realised by","relationship_type":"dependency","role":"RFS"}]`, oldRels,
		"the fixture itself is what the old migrations left")
	require.Contains(t, oldSpecs, "Quality of service class: BE")

	fresh := newEmptyDB(t)
	loadReferenceSpecs(t, fresh)
	newSpecs, newRels := seedRows(t, fresh)
	assert.JSONEq(t, oldSpecs, newSpecs, "specifications: every column, the whole characteristics JSON")
	assert.JSONEq(t, oldRels, newRels, "the CFS_HSI to RFS_GPON relationship row")
}
