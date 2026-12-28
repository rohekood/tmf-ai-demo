package postgres

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// danglingContentQuery is the detection query published in docs/RELEASE_NOTES.md; the test below
// runs it and checks the notes still contain exactly this text.
const danglingContentQuery = "SELECT id, owner_id, name FROM party_attachments WHERE ref_type = 'Internal' AND NOT EXISTS (SELECT 1 FROM attachment_contents c WHERE c.id::text = lower(ref_id));"

var migrationDBSeq atomic.Int64

// newMigrationDB creates an empty database in the shared container (so the migration can be
// applied step by step without disturbing the other tests) and returns it with its migrator.
func newMigrationDB(t *testing.T) (*gorm.DB, *migrate.Migrate) {
	t.Helper()
	admin, connStr := setupTestDB(t)
	name := fmt.Sprintf("mig_%d_%d", migrationDBSeq.Add(1), len(uuid.NewString()))
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	connStr = strings.Replace(connStr, "/testdb?", "/"+name+"?", 1)
	require.Contains(t, connStr, name)

	_, filename, _, _ := runtime.Caller(0)
	m, err := migrate.New("file://"+filepath.Join(filepath.Dir(filename), "migrations"), connStr)
	require.NoError(t, err)
	db, err := gorm.Open(gormPostgres.Open(connStr), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() {
		srcErr, dbErr := m.Close()
		assert.NoError(t, srcErr)
		assert.NoError(t, dbErr)
		_ = sqlDB.Close()
		_ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error
	})
	return db, m
}

func contentOwners(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	type row struct{ ID, PartyID string }
	var rows []row
	require.NoError(t, db.Raw("SELECT id, party_id FROM attachment_contents").Scan(&rows).Error)
	out := map[string]string{}
	for _, r := range rows {
		out[r.ID] = r.PartyID
	}
	return out
}

// Migration 000013 scopes attachment_contents to a party. It is applied on top of legacy data:
// owned content survives, content linked only through another party's refId is not handed to
// that party, and everything no attachment id owns is deleted.
func TestMigration000013_BackfillAndDown(t *testing.T) {
	db, m := newMigrationDB(t)
	require.NoError(t, m.Migrate(12))

	owned, exploited, refOnly, s3Typed, unowned, upperRef := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	for _, p := range []string{"mig-p1", "mig-p2", "mig-p3"} {
		require.NoError(t, db.Exec("INSERT INTO parties (id, type, status) VALUES (?, 'Individual', 'Active')", p).Error)
	}
	for _, id := range []string{owned, exploited, refOnly, s3Typed, unowned, upperRef} {
		require.NoError(t, db.Exec("INSERT INTO attachment_contents (id, data) VALUES (?, ?)", id, []byte("bytes-"+id)).Error)
	}
	att := func(id, owner, refType, refID string) {
		require.NoError(t, db.Exec(`INSERT INTO party_attachments (id, owner_id, name, mime_type, ref_type, ref_id)
			VALUES (?, ?, 'n', 'text/plain', ?, ?)`, id, owner, refType, refID).Error)
	}
	att(owned, "mig-p1", "Internal", owned)                // owned: own id
	att(exploited, "mig-p1", "Internal", exploited)        // owner of the content ...
	att(uuid.NewString(), "mig-p2", "Internal", exploited) // ... and a foreign attachment pointing at it
	lostID := uuid.NewString()
	att(lostID, "mig-p3", "Internal", refOnly)                     // refId only, id differs: the known loss
	att(s3Typed, "mig-p3", "S3", "s3://b/k")                       // id matches but not Internal
	att(upperRef, "mig-p1", "Internal", strings.ToUpper(upperRef)) // upper-case refId of surviving content: not lost
	// unowned has no attachment at all

	require.NoError(t, m.Migrate(13))

	// The release-notes query returns exactly the attachments left without bytes: the known loss
	// (its content was deleted) and nothing else (owned and S3 rows, and a foreign attachment
	// whose refId still points at surviving content).
	type dangling struct{ ID, OwnerID, Name string }
	var lost []dangling
	require.NoError(t, db.Raw(danglingContentQuery).Scan(&lost).Error)
	assert.Equal(t, []dangling{{ID: lostID, OwnerID: "mig-p3", Name: "n"}}, lost)
	notes, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "RELEASE_NOTES.md"))
	require.NoError(t, err)
	assert.Contains(t, string(notes), danglingContentQuery, "the documented query is the tested one")

	assert.Equal(t, map[string]string{owned: "mig-p1", exploited: "mig-p1", upperRef: "mig-p1"}, contentOwners(t, db),
		"only content owned through attachment.id survives, and never goes to the party that merely references it")

	var nullable string
	require.NoError(t, db.Raw(`SELECT is_nullable FROM information_schema.columns
		WHERE table_name = 'attachment_contents' AND column_name = 'party_id'`).Row().Scan(&nullable))
	assert.Equal(t, "NO", nullable)
	assert.Error(t, db.Exec("INSERT INTO attachment_contents (id, party_id, data) VALUES (?, 'no-such-party', ?)",
		uuid.NewString(), []byte("x")).Error, "the foreign key rejects an unknown party")

	require.NoError(t, db.Exec("DELETE FROM parties WHERE id = 'mig-p1'").Error)
	assert.Empty(t, contentOwners(t, db), "content goes with its party")

	// Down: the column, key and index go; deleted rows are not restored.
	require.NoError(t, m.Migrate(12))
	var cols int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'attachment_contents' AND column_name = 'party_id'`).Scan(&cols).Error)
	assert.Zero(t, cols)
	var idx int64
	require.NoError(t, db.Raw("SELECT count(*) FROM pg_indexes WHERE indexname = 'idx_attachment_contents_party'").Scan(&idx).Error)
	assert.Zero(t, idx)

	// Up again on the table as it is now.
	require.NoError(t, m.Migrate(13))
}

// Migration 000014 widens ref_id to hold a 2048-character attachment url; the down migration
// narrows it back and refuses (rather than truncates) when a longer value is stored.
func TestMigration000014_RefIDLength(t *testing.T) {
	db, m := newMigrationDB(t)
	require.NoError(t, m.Migrate(13))
	require.NoError(t, db.Exec("INSERT INTO parties (id, type, status) VALUES ('mig14', 'Individual', 'Active')").Error)
	insert := func(refID string) error {
		return db.Exec(`INSERT INTO party_attachments (id, owner_id, name, mime_type, ref_type, ref_id)
			VALUES (?, 'mig14', 'n', 'text/plain', 'S3', ?)`, uuid.NewString(), refID).Error
	}
	long := "https://example.com/" + strings.Repeat("a", 2048-len("https://example.com/"))
	assert.Error(t, insert(long), "255 characters before the migration")

	require.NoError(t, m.Migrate(14))
	assert.NoError(t, insert(long))
	assert.Error(t, insert(long+"a"), "the column still has a bound")

	assert.Error(t, m.Migrate(13), "down refuses to truncate a long ref_id")
	require.NoError(t, db.Exec("DELETE FROM party_attachments").Error)
	require.NoError(t, m.Force(14))
	require.NoError(t, m.Migrate(13))
	assert.Error(t, insert(long))
}

// Migration 000016 adds the partial index the outbox pruner uses to find PUBLISHED rows by age;
// its down drops it and the up creates it again.
func TestMigration000016_OutboxPublishedIndex(t *testing.T) {
	db, m := newMigrationDB(t)
	indexDef := func() string {
		var def string
		require.NoError(t, db.Raw(`SELECT COALESCE(max(indexdef), '') FROM pg_indexes
			WHERE tablename = 'outbox_events' AND indexname = 'idx_outbox_published'`).Scan(&def).Error)
		return def
	}

	require.NoError(t, m.Migrate(15))
	assert.Empty(t, indexDef(), "the index does not exist before 000016")

	require.NoError(t, m.Steps(1))
	up := indexDef()
	assert.Contains(t, up, "(created_at)")
	assert.Contains(t, up, "WHERE")
	assert.Contains(t, up, "'PUBLISHED'")

	require.NoError(t, m.Steps(-1))
	assert.Empty(t, indexDef(), "the down migration drops the index")

	require.NoError(t, m.Steps(1))
	assert.Equal(t, up, indexDef(), "the up migration recreates the same index")
}
