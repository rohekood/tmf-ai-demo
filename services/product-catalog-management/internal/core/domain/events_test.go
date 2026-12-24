package domain

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The offering-deleted wire format: deletedAt is the catalog's own delete time, and an event
// from before it existed (only {id}) still parses.
func TestProductOfferingDeletedEvent_Wire(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	b, err := json.Marshal(ProductOfferingDeletedEvent{ID: "o1", DeletedAt: at})
	require.NoError(t, err)
	assert.JSONEq(t, `{"id":"o1","deletedAt":"2026-12-01T10:00:00Z"}`, string(b))

	var old ProductOfferingDeletedEvent
	require.NoError(t, json.Unmarshal([]byte(`{"id":"o1"}`), &old))
	assert.Equal(t, "o1", old.ID)
	assert.True(t, old.DeletedAt.IsZero())
}
