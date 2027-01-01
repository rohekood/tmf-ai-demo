package repository_test

import (
	"context"
	"strings"
	"testing"

	"github.com/golang-migrate/migrate/v4"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
)

const (
	upperID = "0A1B2C3D-0000-4000-8000-ABCDEF012345"
	lowerID = "0a1b2c3d-0000-4000-8000-abcdef012345"
)

// canonicalInputs is the list the Go and the SQL canonical form are compared on: every form of a
// uuid, forms that only look like one, odd lengths and white space (which neither side trims).
func canonicalInputs() []string {
	hex32 := strings.ReplaceAll(upperID, "-", "")
	in := []string{
		"", " ", "x", "Customer-ABC", "  padded-id  ", upperID, lowerID, hex32, strings.ToLower(hex32),
		"{" + upperID + "}", "(" + upperID + ")", "x" + upperID + "y", "[" + upperID + "]", "{" + upperID + "]", "{" + upperID, upperID + "}",
		"urn:uuid:" + upperID, "URN:UUID:" + upperID, "Urn:Uuid:" + lowerID, "urn:uuid:" + hex32, "urn:uuid:", "uuid:" + upperID,
		hex32[:31], hex32 + "0", hex32[:31] + "g", upperID[:35] + "g", strings.Replace(upperID, "-", "_", 1),
		" " + upperID, upperID + "\n", "\u00a0" + upperID, "\u0130" + upperID, upperID + "\u212a", "日本語-customer",
		"00000000-0000-0000-0000-000000000000", "GGGGGGGG-GGGG-GGGG-GGGG-GGGGGGGGGGGG", "erased-0b0b3b3e-5d5a-4a4a-8a8a-1c1c1c1c1c1c",
	}
	// Every single-character mutation of a hyphenated and a hex form, at each position.
	for _, base := range []string{upperID, hex32} {
		for i := range base {
			in = append(in, base[:i]+"g"+base[i+1:], base[:i]+base[i+1:], base[:i]+"-"+base[i:])
		}
	}
	return in
}

// The SQL canonical_customer_id (migration 000008), which the triggers apply to every write, agrees
// with erasure.CanonicalCustomerID on every input.
func TestCanonicalCustomerID_SQLAgreesWithGo(t *testing.T) {
	db := setupDB(t)
	for _, in := range canonicalInputs() {
		var got string
		require.NoError(t, db.Raw(`SELECT canonical_customer_id(?)`, in).Scan(&got).Error, "%q", in)
		assert.Equal(t, erasure.CanonicalCustomerID(in), got, "input %q", in)
	}
}

// The actor helper rewrites uuids only: a staff or system name is left as it is.
func TestCanonicalActorID_OnlyUUIDsAreRewritten(t *testing.T) {
	db := setupDB(t)
	for in, want := range map[string]string{
		upperID: lowerID, "{" + upperID + "}": lowerID, "Staff.Bob": "Staff.Bob", " " + upperID: " " + upperID, "": "",
	} {
		var got string
		require.NoError(t, db.Raw(`SELECT canonical_actor_id(?)`, in).Scan(&got).Error)
		assert.Equal(t, want, got, "input %q", in)
	}
	var none *string
	require.NoError(t, db.Raw(`SELECT canonical_actor_id(NULL)`).Scan(&none).Error)
	assert.Nil(t, none)
}

func insertDecomposition(t *testing.T, db *gorm.DB, customer, serviceOrder string) string {
	t.Helper()
	id := uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO decompositions (id, order_id, customer_id, service_order) VALUES (?, ?, ?, ?::jsonb)`,
		id, uuid.NewString(), customer, serviceOrder).Error)
	return id
}

// Raw SQL, as a pod of the previous release, a seed script or a person writes it, lands in the
// canonical form (insert, and update of the columns), the audit trigger sees the canonical id, and an
// erase by the canonical id then leaves nothing of the customer.
func TestCanonicalTriggers_RawWritesAreCanonicalAndErasedWholly(t *testing.T) {
	db := setupDB(t)
	customer := uuid.NewString()
	upper := strings.ToUpper(customer)
	so := func(id string) string { return `{"customerId":"` + id + `","serviceOrderItem":[]}` }
	a := insertDecomposition(t, db, upper, so("{"+upper+"}"))
	b := insertDecomposition(t, db, "urn:uuid:"+customer, so(strings.ReplaceAll(customer, "-", "")))
	c := insertDecomposition(t, db, "plain-id", `{}`)
	require.NoError(t, db.Exec(`UPDATE decompositions SET customer_id = ? WHERE id = ?`, strings.ReplaceAll(upper, "-", ""), c).Error)
	d := insertDecomposition(t, db, customer, `{}`)
	require.NoError(t, db.Exec(`UPDATE decompositions SET service_order = ?::jsonb WHERE id = ?`, so(upper), d).Error)
	e := insertDecomposition(t, db, "Other-Customer", so("Other-Customer"))
	odd1, odd2 := insertDecomposition(t, db, "Odd", `[1]`), insertDecomposition(t, db, "Odd", `"a string"`)
	require.NoError(t, db.Exec(`INSERT INTO outbox_events (id, topic, payload, headers) VALUES
		(?, 'cmd.service.order.create', ?::jsonb, ?::jsonb),
		(?, 'evt.service.order.state.changed', ?::jsonb, NULL),
		(?, 'cmd.other', '"scalar"', '{"user":"Staff.Bob","X-User-ID":7}')`,
		uuid.NewString(), so(upper), `{"user":"`+upper+`","X-User-ID":"{`+upper+`}","X-Correlation-ID":"c"}`,
		uuid.NewString(), `{"serviceOrder":{"customerId":"`+upper+`"}}`,
		uuid.NewString()).Error)

	assert.Equal(t, 4, count(t, db, `SELECT count(*) FROM decompositions WHERE id IN (?,?,?,?) AND customer_id = ?`, a, b, c, d, customer), "every form of the id is stored canonically")
	assert.Equal(t, 3, count(t, db, `SELECT count(*) FROM decompositions WHERE id IN (?,?,?) AND service_order ->> 'customerId' = ?`, a, b, d, customer))
	assert.Equal(t, "Other-Customer", func() (s string) {
		require.NoError(t, db.Raw(`SELECT customer_id FROM decompositions WHERE id = ?`, e).Scan(&s).Error)
		return
	}())
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM decompositions WHERE id IN (?,?) AND customer_id = 'Odd' AND service_order::text IN ('[1]', '"a string"')`, odd1, odd2), "a service order that is not an object is left alone")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM outbox_events WHERE payload::text LIKE ? OR headers::text LIKE ?`, "%"+upper+"%", "%"+upper+"%"))
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM outbox_events WHERE payload::text LIKE ?`, "%"+customer+"%"))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM outbox_events WHERE headers ->> 'user' = ? AND headers ->> 'X-User-ID' = ?`, customer, customer))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM outbox_events WHERE headers ->> 'user' = 'Staff.Bob' AND headers -> 'X-User-ID' = '7'::jsonb`), "a staff name and a non-string are left alone")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'decompositions' AND (new_data ->> 'customer_id' = ? OR new_data::text LIKE ?)`, upper, "%"+upper+"%"), "the audit trigger sees the canonical id")

	require.NoError(t, newEraser(t, db).EraseCustomer(context.Background(), customer))

	assert.Zero(t, count(t, db, `SELECT count(*) FROM decompositions WHERE customer_id = ? OR service_order::text ILIKE ?`, customer, "%"+customer+"%"))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data::text ILIKE ? OR original_data::text ILIKE ?`, "%"+customer+"%", "%"+customer+"%"))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM outbox_events WHERE payload::text ILIKE ? AND status = 'PENDING'`, "%"+customer+"%"))
}

// Migration 000008 on a database that holds rows written by the previous release: ids in other forms
// become canonical in the tables, the outbox and the audit copies (also user_name when it is a uuid), a
// staff name is left alone, the down migration drops the functions and triggers, and a database that
// already holds canonical ids changes nothing.
func TestMigration000008_RewritesIdsOfTheRowsOfThePreviousRelease(t *testing.T) {
	admin := setupDB(t)
	name := "decomposition_migration_canonical"
	require.NoError(t, admin.Exec("DROP DATABASE IF EXISTS "+name+" WITH (FORCE)").Error)
	require.NoError(t, admin.Exec("CREATE DATABASE "+name).Error)
	t.Cleanup(func() { _ = admin.Exec("DROP DATABASE IF EXISTS " + name + " WITH (FORCE)").Error })
	url := strings.Replace(strings.TrimSpace(dbURL), "/backstage?", "/"+name+"?", 1)

	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", url)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	require.NoError(t, m.Migrate(7))
	db, err := gorm.Open(gormPostgres.Open(url), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })

	as := func(user string, stmt string, args ...any) {
		require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
			require.NoError(t, tx.Exec(`SELECT set_config('app.current_user', ?, true)`, user).Error)
			return tx.Exec(stmt, args...).Error
		}))
	}
	insert := `INSERT INTO decompositions (id, order_id, customer_id, service_order) VALUES (?, ?, ?, ?::jsonb)`
	so := func(id string) string { return `{"customerId":"` + id + `"}` }
	first, second, third, fourth := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	as("{"+upperID+"}", insert, first, uuid.NewString(), upperID, so("{"+upperID+"}"))
	as("Staff.Bob", insert, second, uuid.NewString(), " "+lowerID, so(" "+lowerID))
	as("system.order-decomposition", insert, third, uuid.NewString(), lowerID, so(lowerID))
	as(upperID, insert, fourth, uuid.NewString(), "plain-id", `[]`)
	require.NoError(t, db.Exec(`INSERT INTO outbox_events (id, topic, payload, headers) VALUES
		(?, 't', ?::jsonb, ?::jsonb), (?, 't', ?::jsonb, NULL), (?, 't', '1', '{"user":"Staff.Bob"}')`,
		uuid.NewString(), so(upperID), `{"user":"`+upperID+`"}`,
		uuid.NewString(), `{"serviceOrder":{"customerId":"urn:uuid:`+upperID+`"}}`, uuid.NewString()).Error)

	require.NoError(t, m.Up())

	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM decompositions WHERE customer_id = ? AND service_order ->> 'customerId' = ?`, lowerID, lowerID))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM decompositions WHERE customer_id = ?`, " "+lowerID), "an id that is not a uuid as it is (padding included) stays")
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE table_name = 'decompositions' AND new_data ->> 'customer_id' = ?`, " "+lowerID))
	assert.EqualValues(t, 2, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE new_data ->> 'customer_id' = ?`, lowerID))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name ILIKE ? AND user_name <> ?`, "%0a1b2c3d%", lowerID))
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = ?`, lowerID), "a uuid actor in another form is rewritten")
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'Staff.Bob'`), "a staff name is left alone")
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE user_name = 'system.order-decomposition'`))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM outbox_events WHERE payload ->> 'customerId' = ? AND headers ->> 'user' = ?`, lowerID, lowerID))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM outbox_events WHERE payload -> 'serviceOrder' ->> 'customerId' = ?`, lowerID))
	assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM outbox_events WHERE headers ->> 'user' = 'Staff.Bob'`))
	assert.Equal(t, 0, count(t, db, `SELECT count(*) FROM audit.logged_actions WHERE action = 'U' AND table_name = 'decompositions'`), "the rewrite leaves no audit row of its own")

	require.NoError(t, m.Migrate(7), "the down migration drops the functions and the triggers")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM pg_proc WHERE proname LIKE 'canonical%'`))
	assert.Zero(t, count(t, db, `SELECT count(*) FROM pg_trigger WHERE tgname = 'a_canonical_customer_id'`))
	require.NoError(t, m.Up(), "and up again: nothing left to rewrite")
	assert.Equal(t, 2, count(t, db, `SELECT count(*) FROM decompositions WHERE customer_id = ?`, lowerID))
}
