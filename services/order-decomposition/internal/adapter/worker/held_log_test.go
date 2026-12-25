package worker

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"tmf/pkg/rabbitmq"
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
	for _, id := range []string{"a", "b", "c", "d"} {
		h.published("k", id, t0.Add(2*heldLogInterval))
	}
	log, _, _ = h.held("k", "e", t0, t0.Add(2*heldLogInterval+time.Second))
	assert.True(t, log)
}

// Streams of one topic but different error classes are limited independently, and a publish
// forgets the row from all of the topic's streams.
func TestHeldLog_ErrorClasses(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var h heldLog
	a, b := logKey{"k", "error"}, logKey{"k", "timeout"}

	log, _, _ := h.seen(a, "1", t0, t0)
	assert.True(t, log)
	log, _, _ = h.seen(a, "1", t0, t0.Add(time.Second))
	assert.False(t, log)
	log, _, _ = h.seen(b, "1", t0, t0.Add(time.Second))
	assert.True(t, log, "another class logs at once")

	h.published("k", "1", t0.Add(time.Second))
	log, _, _ = h.seen(a, "1", t0, t0.Add(2*time.Second))
	assert.True(t, log)
	log, _, _ = h.seen(b, "1", t0, t0.Add(2*time.Second))
	assert.True(t, log)
}

// The id set is bounded: rows past maxTrackedRows are still counted.
func TestHeldLog_BoundedIDs(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var h heldLog
	for i := range maxTrackedRows + 5 {
		h.held("k", fmt.Sprint(i), t0, t0)
	}
	assert.Len(t, h.keys[logKey{topic: "k"}].ids, maxTrackedRows)
	log, rows, _ := h.held("k", "0", t0, t0.Add(heldLogInterval))
	assert.True(t, log)
	assert.Equal(t, maxTrackedRows+5, rows)
	assert.Zero(t, h.keys[logKey{topic: "k"}].overflow)
}

func TestPublishErrClass(t *testing.T) {
	assert.Equal(t, "nacked", publishErrClass(fmt.Errorf("x: %w", rabbitmq.ErrNacked)))
	assert.Equal(t, "timeout", publishErrClass(fmt.Errorf("x: %w", context.DeadlineExceeded)))
	assert.Equal(t, "canceled", publishErrClass(fmt.Errorf("x: %w", context.Canceled)))
	assert.Equal(t, "error", publishErrClass(errors.New("boom")))
}

// A row that keeps failing next to a row that keeps succeeding on the same routing key stays
// rate-limited: the success forgets only its own id, not the failing row's stream.
func TestHeldLog_FlappingStaysLimited(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var h heldLog
	key := logKey{"k", "nacked"}
	logs := 0
	for i := range 18 { // three minutes of 10s polls
		now := t0.Add(time.Duration(i) * 10 * time.Second)
		if log, _, _ := h.seen(key, "bad", t0, now); log {
			logs++
		}
		h.published("k", "good", now)
	}
	assert.Equal(t, 3, logs, "one log per window, not one per poll")
}

// A success removes the row from the stream; the stream is dropped once no row of it is left.
func TestHeldLog_PublishedDropsEmptyStreams(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var h heldLog
	key := logKey{"k", "error"}
	h.seen(key, "a", t0, t0)
	h.seen(key, "b", t0, t0)
	h.published("k", "a", t0)
	assert.Contains(t, h.keys, key)
	h.published("k", "b", t0)
	assert.NotContains(t, h.keys, key)
	h.published("k", "never-seen", t0) // no stream: nothing to do
	// The unroutable stream is per topic too.
	h.held("k", "c", t0, t0)
	h.published("k", "c", t0)
	assert.Empty(t, h.keys)
}

// Rows past the cap are not remembered: a success for one of them cannot be matched, so the stream
// is kept until it expires rather than dropped early.
func TestHeldLog_OverflowStream(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var h heldLog
	key := logKey{"k", "error"}
	for i := range maxTrackedRows + 1 {
		h.seen(key, fmt.Sprint(i), t0, t0)
	}
	for i := range maxTrackedRows {
		h.published("k", fmt.Sprint(i), t0)
	}
	assert.Contains(t, h.keys, key, "one untracked row may still be failing")
	h.published("k", "unremembered", t0) // consumes the overflow count
	assert.NotContains(t, h.keys, key)
}

// Streams idle for more than one window (never seen again, no success) expire.
func TestHeldLog_IdleStreamsExpire(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var h heldLog
	h.seen(logKey{"gone", "error"}, "a", t0, t0)
	h.held("gone2", "a", t0, t0)
	h.seen(logKey{"live", "error"}, "a", t0, t0)
	later := t0.Add(heldLogInterval + 30*time.Second)
	h.seen(logKey{"live", "error"}, "a", t0, later) // sweeps on activity
	assert.Len(t, h.keys, 1)
	assert.Contains(t, h.keys, logKey{"live", "error"})

	// A success also sweeps.
	h.seen(logKey{"gone", "error"}, "a", t0, later)
	h.published("other", "x", later.Add(2*heldLogInterval))
	assert.Empty(t, h.keys)
}
