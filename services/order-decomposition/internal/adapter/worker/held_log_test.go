package worker

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestHeldLog(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var h heldLog

	// The first held row of a key logs at once, with itself as the only held row.
	log, rows, age := h.held("k", "a", t0.Add(-time.Hour), t0)
	assert.True(t, log)
	assert.Equal(t, 1, rows)
	assert.Equal(t, time.Hour, age)

	// Retries and more rows inside the interval stay quiet.
	for i, id := range []string{"a", "b", "c"} {
		log, _, _ = h.held("k", id, t0.Add(-time.Duration(i+1)*time.Minute), t0.Add(time.Duration(i+1)*10*time.Second))
		assert.False(t, log, "row %s inside the interval", id)
	}

	// After the interval it logs the distinct rows (a is counted once) and the oldest age.
	log, rows, age = h.held("k", "a", t0.Add(-time.Hour), t0.Add(heldLogInterval))
	assert.True(t, log)
	assert.Equal(t, 3, rows)
	assert.Equal(t, time.Hour+heldLogInterval, age)

	// The window restarts: quiet again, and the next log counts only the new window.
	log, _, _ = h.held("k", "d", t0, t0.Add(heldLogInterval+time.Second))
	assert.False(t, log)
	log, rows, age = h.held("k", "d", t0, t0.Add(2*heldLogInterval))
	assert.True(t, log)
	assert.Equal(t, 1, rows)
	assert.Equal(t, 2*heldLogInterval, age)

	// Keys are independent, and a clock behind created_at never gives a negative age.
	log, _, age = h.held("other", "z", t0.Add(time.Hour), t0)
	assert.True(t, log)
	assert.Zero(t, age)

	// A successful publish forgets the key: the next hold logs at once.
	h.published("k")
	log, _, _ = h.held("k", "e", t0, t0.Add(2*heldLogInterval+time.Second))
	assert.True(t, log)
}
