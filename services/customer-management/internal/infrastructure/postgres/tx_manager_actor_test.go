package postgres

import (
	"context"
	"strings"
	"testing"

	"tmf/services/customer-management/internal/domain"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The audit actor is canonicalised when recorded (erasure.CanonicalCustomerID): a uuid customer id in
// upper case, braced or unhyphenated is audited lower case and hyphenated, so the erase's exact
// audit.user_name match finds it; a non-uuid actor (staff, operator) is recorded as given.
func TestRunInTransactionRecordsAUuidActorInCanonicalForm(t *testing.T) {
	db, _ := setupTestDB(t)
	tm := NewTransactionManager(db)
	customer := uuid.NewString()
	actorOf := func(actor string) string {
		var got string
		ctx := context.WithValue(context.Background(), domain.UserContextKey, actor)
		require.NoError(t, tm.RunInTransaction(ctx, func(ctx context.Context) error {
			return GetTx(ctx, db).Raw(`SELECT current_setting('app.current_user', true)`).Scan(&got).Error
		}))
		return got
	}
	for name, actor := range map[string]string{
		"upper case": strings.ToUpper(customer), "braced": "{" + customer + "}", "unhyphenated": strings.ReplaceAll(customer, "-", ""),
		"canonical": customer,
	} {
		assert.Equal(t, customer, actorOf(actor), name)
	}
	assert.Equal(t, "Staff.Bob", actorOf("Staff.Bob"), "a non-uuid actor is recorded as given")
}
