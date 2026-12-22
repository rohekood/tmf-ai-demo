package postgres_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The repository only creates qualification_sessions rows (its Update and Delete were removed),
// so no production path in the service reaches the UPDATE and DELETE branches of the audit trigger. Raw SQL keeps those branches under test:
// the trigger belongs to the schema, and dropping it from a migration must fail a test.
func TestQualificationSessionsAuditTriggerCoversUpdateAndDelete(t *testing.T) {
	db, _ := startPG(t)
	resetAudit(t, db)

	tx, err := db.Begin()
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = tx.Exec(`SELECT set_config('app.current_user', 'raw-sql-user', true)`)
	require.NoError(t, err)
	_, err = tx.Exec(`INSERT INTO qualification_sessions (id, customer_id, address, qualified_offers, status)
		VALUES ('11111111-1111-1111-1111-111111111111', '22222222-2222-2222-2222-222222222222', '{}', '[]', 'Qualified')`)
	require.NoError(t, err)
	_, err = tx.Exec(`UPDATE qualification_sessions SET status = 'Expired'
		WHERE id = '11111111-1111-1111-1111-111111111111'`)
	require.NoError(t, err)
	_, err = tx.Exec(`DELETE FROM qualification_sessions WHERE id = '11111111-1111-1111-1111-111111111111'`)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	for _, action := range []string{"I", "U", "D"} {
		assert.Equal(t, []string{"raw-sql-user"}, auditUsers(t, db, "qualification_sessions", action), "action %s", action)
	}
}
