package postgres

import (
	"context"
	"time"

	"tmf/pkg/erasure"
	"tmf/services/party-management/internal/domain"
)

// testOutboxRetention is the outbox retention the repositories of the tests scrub up to.
const testOutboxRetention = 7 * 24 * time.Hour

// testKeys are the erasure keys of the tests: the public development key (APP_ENV=test).
var testKeys = func() *erasure.Keys {
	keys, err := erasure.LoadConsumerKeys(func(k string) string {
		if k == erasure.EnvAppEnv {
			return "test"
		}
		return ""
	})
	if err != nil {
		panic(err)
	}
	return keys
}()

// DeleteParty is the test setup's hard delete of a party in any status: the production code has no
// delete that is not the erase (ErasePerson), so the tests use it too.
func (r *PartyRepository) DeleteParty(ctx context.Context, id string) error {
	_, err := r.ErasePerson(ctx, id, domain.PartyStatusInitialized, domain.PartyStatusActive,
		domain.PartyStatusDeletionPending, domain.PartyStatusDeleted)
	return err
}
