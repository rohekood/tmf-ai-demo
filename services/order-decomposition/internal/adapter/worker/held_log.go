package worker

import "time"

// heldLogInterval is the least time between two warnings/errors for one routing key (and error class).
const heldLogInterval = time.Minute

// maxTrackedRows bounds the row ids a window remembers for de-duplication. A window sees at most
// batchSize rows per poll (500ms), so about 1200 distinct rows a minute: this cap is above that.
// Rows past the cap are counted without being remembered (a retried one may be counted twice).
const maxTrackedRows = 2048

// logKey identifies one rate-limited stream: a routing key and an error class ("" for the
// unroutable warning).
type logKey struct{ topic, class string }

// logWindow is what the relay has seen for one logKey since it last logged.
type logWindow struct {
	lastLog  time.Time
	lastSeen time.Time
	failing  map[string]struct{} // rows seen and not yet published, up to maxTrackedRows; survives a log
	failOver int                 // rows seen past maxTrackedRows (not matchable on success)
	ids      map[string]struct{} // distinct rows seen since lastLog, up to maxTrackedRows
	overflow int                 // rows seen past maxTrackedRows
	oldest   time.Time           // created_at of the oldest of them
}

// heldLog rate-limits the relay's per-row log lines (the "no queue bound" warning and the generic
// publish failure): it asks for a log when a key is first seen, then at most once per interval per
// key, with the number of rows seen in the window and the age of the oldest. Rows are
// de-duplicated (a row is retried every holdBackoff, about six times a window) by a bounded id set:
// a bare counter would count attempts, not rows. A successful publish of a row forgets only that
// row from the topic's streams, and a stream with no row left is dropped, so the next outage logs
// at once again while a row that keeps failing beside succeeding ones stays rate-limited. Rows past
// maxTrackedRows cannot be matched to a success: such a stream is kept until it is idle. A stream
// not seen for more than one heldLogInterval (its rows gone without a success) expires, so the
// state stays bounded. Used only from the relay's single polling goroutine
// (processEvents is not called concurrently on one worker), so it needs no lock.
type heldLog struct {
	keys map[logKey]*logWindow
}

// held records that row id (created at createdAt) of topic was held at now; see seen.
func (h *heldLog) held(topic, id string, createdAt, now time.Time) (log bool, rows int, oldestAge time.Duration) {
	return h.seen(logKey{topic: topic}, id, createdAt, now)
}

// seen records that row id (created at createdAt) was seen under key at now. When it returns
// log=true the caller logs with rows and oldestAge.
func (h *heldLog) seen(key logKey, id string, createdAt, now time.Time) (log bool, rows int, oldestAge time.Duration) {
	if h.keys == nil {
		h.keys = map[logKey]*logWindow{}
	}
	h.expire(now)
	k, ok := h.keys[key]
	if !ok {
		k = &logWindow{lastLog: now, ids: map[string]struct{}{}, failing: map[string]struct{}{}, oldest: createdAt}
		h.keys[key] = k
		log = true
	}
	k.lastSeen = now
	if _, dup := k.failing[id]; !dup {
		if len(k.failing) < maxTrackedRows {
			k.failing[id] = struct{}{}
		} else {
			k.failOver++
		}
	}
	if _, dup := k.ids[id]; !dup {
		if len(k.ids) < maxTrackedRows {
			k.ids[id] = struct{}{}
		} else {
			k.overflow++
		}
	}
	if k.oldest.IsZero() || createdAt.Before(k.oldest) {
		k.oldest = createdAt
	}
	if !log && now.Sub(k.lastLog) >= heldLogInterval {
		log = true
	}
	if !log {
		return false, 0, 0
	}
	rows, oldestAge = len(k.ids)+k.overflow, max(now.Sub(k.oldest), 0)
	k.lastLog = now
	k.ids = map[string]struct{}{}
	k.overflow = 0
	k.oldest = time.Time{}
	return true, rows, oldestAge
}

// published records that row id of topic was published at now: it is no longer failing or held.
// A stream left with no row is dropped (the topic is routable again).
func (h *heldLog) published(topic, id string, now time.Time) {
	h.expire(now)
	for key, k := range h.keys {
		if key.topic != topic {
			continue
		}
		if _, ok := k.failing[id]; ok {
			delete(k.failing, id)
		} else if k.failOver > 0 {
			k.failOver-- // possibly one of the rows that were not remembered
		}
		if len(k.failing) == 0 && k.failOver == 0 {
			delete(h.keys, key)
		}
	}
}

// expire drops the streams not seen for more than one window.
func (h *heldLog) expire(now time.Time) {
	for key, k := range h.keys {
		if now.Sub(k.lastSeen) > heldLogInterval {
			delete(h.keys, key)
		}
	}
}
