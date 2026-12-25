package repository_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/resource-allocation/internal/adapter/repository"
)

func TestOutboxEventModel_DefaultsTheIDAndStatusOfANewRow(t *testing.T) {
	db := newDB(t)

	row := repository.OutboxEventModel{RoutingKey: "evt.x", Payload: []byte(`{}`)}
	require.NoError(t, db.Create(&row).Error)
	assert.Len(t, row.ID, 36, "a generated UUID")
	assert.Equal(t, repository.StatusPending, row.Status)
	assert.NotZero(t, row.CreatedAt)

	kept := repository.OutboxEventModel{ID: "7c9e6679-7425-40de-944b-e07fc1f90ae7", RoutingKey: "evt.y", Payload: []byte(`{}`), Status: repository.StatusFailed}
	require.NoError(t, db.Create(&kept).Error)
	assert.Equal(t, "7c9e6679-7425-40de-944b-e07fc1f90ae7", kept.ID)
	assert.Equal(t, repository.StatusFailed, kept.Status)
	assert.Equal(t, "outbox_events", kept.TableName())
}

func TestOutboxEvents_TableRefusesAnUnknownStatusAndIsNotAudited(t *testing.T) {
	db := newDB(t)

	bad := db.Exec(`INSERT INTO outbox_events (id, routing_key, payload, status) VALUES (gen_random_uuid(), 'k', '{}', 'WEIRD')`)
	assert.ErrorContains(t, bad.Error, "outbox_events_status_check")

	require.NoError(t, db.Create(&repository.OutboxEventModel{RoutingKey: "k", Payload: []byte(`{}`)}).Error)
	var audited int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'outbox_events'`).Scan(&audited).Error)
	assert.Zero(t, audited, "outbox_events carries no audit trigger (migration 000004)")
}
