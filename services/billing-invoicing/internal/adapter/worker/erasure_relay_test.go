package worker_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/services/billing-invoicing/internal/adapter/repository"
)

// The confirmation of an erase goes to privacy.events (docs/interfaces/customer-erasure.json), never
// with a user or a correlation id, whatever its row's headers hold; another event keeps its exchange.
func TestProcessBatch_TheErasureConfirmationGoesToPrivacyEventsWithoutIdentity(t *testing.T) {
	w, pub, db := newWorker(t)
	conf := add(t, db, erasure.ConfirmationRoutingKey, repository.StatusPending, `{"X-User-ID":"alice","X-Correlation-ID":"corr-9"}`)
	bill := add(t, db, "evt.bill.issued", repository.StatusPending, `{"X-User-ID":"alice","X-Correlation-ID":"corr-9"}`)

	w.ProcessBatch(context.Background())

	require.Equal(t, 2, pub.count())
	byKey := map[string]published{}
	for _, c := range pub.calls {
		byKey[c.Key] = c
	}
	assert.Equal(t, erasure.ConfirmationExchange, byKey[erasure.ConfirmationRoutingKey].Exchange)
	assert.Nil(t, byKey[erasure.ConfirmationRoutingKey].User)
	assert.Nil(t, byKey[erasure.ConfirmationRoutingKey].Corr)
	assert.Equal(t, "ex.domain.billing", byKey["evt.bill.issued"].Exchange)
	assert.Equal(t, "alice", byKey["evt.bill.issued"].User)
	assert.Equal(t, repository.StatusPublished, load(t, db, conf.ID).Status)
	assert.Equal(t, repository.StatusPublished, load(t, db, bill.ID).Status)
}
