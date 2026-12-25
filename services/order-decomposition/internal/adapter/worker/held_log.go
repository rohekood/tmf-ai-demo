package worker

import "time"

// heldLogInterval is the least time between two "holding" warnings for one routing key.
const heldLogInterval = time.Minute

// heldKey is what the relay has seen held for one routing key since it last logged.
type heldKey struct {
	lastLog time.Time
	ids     map[string]struct{} // distinct rows held since lastLog
	oldest  time.Time           // created_at of the oldest of them
}

// heldLog rate-limits the relay's "no queue bound" warning: it asks for a log when a routing key
// is first held, then at most once per interval per key, with the number of distinct rows held in
// the window and the age of the oldest. A successful publish forgets the key, so the next outage
// logs at once again. Used only from the relay's single polling goroutine (processEvents is not
// called concurrently on one worker), so it needs no lock.
type heldLog struct {
	keys map[string]*heldKey
}

// held records that row id (created at createdAt) of topic was held at now. When it returns
// log=true the caller logs a warning with rows and oldestAge.
func (h *heldLog) held(topic, id string, createdAt, now time.Time) (log bool, rows int, oldestAge time.Duration) {
	if h.keys == nil {
		h.keys = map[string]*heldKey{}
	}
	k, ok := h.keys[topic]
	if !ok {
		k = &heldKey{lastLog: now, ids: map[string]struct{}{}, oldest: createdAt}
		h.keys[topic] = k
		log = true
	}
	k.ids[id] = struct{}{}
	if k.oldest.IsZero() || createdAt.Before(k.oldest) {
		k.oldest = createdAt
	}
	if !log && now.Sub(k.lastLog) >= heldLogInterval {
		log = true
	}
	if !log {
		return false, 0, 0
	}
	rows, oldestAge = len(k.ids), max(now.Sub(k.oldest), 0)
	k.lastLog = now
	k.ids = map[string]struct{}{}
	k.oldest = time.Time{}
	return true, rows, oldestAge
}

// published forgets topic: it is routable again.
func (h *heldLog) published(topic string) { delete(h.keys, topic) }
