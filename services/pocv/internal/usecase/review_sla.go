package usecase

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"time"
	_ "time/tzdata" // the time zone of the working hours must resolve in the distroless image

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
)

// The credit referral review SLA (docs/design/04_order_capture_saga.md s.7): a HELD saga waits for
// a person, so the saga monitor reminds the operator once after ReminderAfter of working time and,
// when the order is still not reviewed after ExpireAfter, rejects it once through the same
// command a person uses (cmd.order.management.review, decision rejected, reason "review expired").
const (
	// DefaultReviewReminderAfter is the working time a held order waits before the operator is
	// reminded (the owner's "about 4 working hours").
	DefaultReviewReminderAfter = 4 * time.Hour
	// DefaultReviewExpireAfter is how long (wall clock, weekends included) a held order waits
	// before it is rejected as expired (the owner's "about 3 days").
	DefaultReviewExpireAfter = 72 * time.Hour
	// DefaultReviewTimezone, DefaultWorkdayStart and DefaultWorkdayEnd define the working hours:
	// Monday to Friday between the two times, in that time zone. Public holidays are not known.
	DefaultReviewTimezone = "Europe/Amsterdam"
	DefaultWorkdayStart   = "09:00" // DefaultReviewSLA's startMin
	DefaultWorkdayEnd     = "17:00" // DefaultReviewSLA's endMin

	// DefaultExpiryResendAfter is how long the monitor waits for Order Management's answer to the
	// expiry command before it sends the command again; DefaultExpiryMaxResends bounds the re-sends,
	// after which the saga is reported once as stuck.
	DefaultExpiryResendAfter = time.Hour
	DefaultExpiryMaxResends  = 3

	// maxReminderAfter bounds ReminderAfter so counting working time stays a short loop.
	maxReminderAfter = 30 * 24 * time.Hour

	// reviewBatch is the page size of the HELD sweep.
	reviewBatch = 100
	// firstHeldCursor is the keyset cursor before the first id (the nil UUID is no saga's id).
	firstHeldCursor = "00000000-0000-0000-0000-000000000000"
)

// ReviewSLA is the review SLA of held credit-referral orders. The zero value is not valid: build
// one with NewReviewSLA (or DefaultReviewSLA).
type ReviewSLA struct {
	// ReminderAfter is the working time after the hold at which the operator is reminded.
	ReminderAfter time.Duration
	// ExpireAfter is the wall-clock time after the hold at which the order is rejected.
	ExpireAfter time.Duration
	// ResendAfter is the wall-clock time after the expiry command (or its last re-send) at which a
	// saga still HELD gets the command again; MaxResends re-sends at most, then one alert.
	ResendAfter time.Duration
	MaxResends  int
	loc         *time.Location
	startMin    int // minutes after midnight the working day starts
	endMin      int // minutes after midnight the working day ends
}

// Enabled reports whether the SLA was built (the zero value, e.g. a test's zero Config, enforces nothing).
func (s ReviewSLA) Enabled() bool { return s.loc != nil }

// DefaultReviewSLA is the owner's policy with the default working hours.
func DefaultReviewSLA() ReviewSLA {
	loc, _ := time.LoadLocation(DefaultReviewTimezone) // embedded tzdata: it always resolves
	return ReviewSLA{
		ReminderAfter: DefaultReviewReminderAfter, ExpireAfter: DefaultReviewExpireAfter, loc: loc,
		ResendAfter: DefaultExpiryResendAfter, MaxResends: DefaultExpiryMaxResends,
		startMin: 9 * 60, endMin: 17 * 60,
	}
}

// NewReviewSLA validates and builds a ReviewSLA: both durations positive (the reminder at most 30
// days), a known IANA time zone, and a workday given as HH:MM start before end.
func NewReviewSLA(reminderAfter, expireAfter time.Duration, timezone, workdayStart, workdayEnd string) (ReviewSLA, error) {
	if reminderAfter <= 0 || reminderAfter > maxReminderAfter {
		return ReviewSLA{}, fmt.Errorf("review reminder %s must be positive and at most %s", reminderAfter, maxReminderAfter)
	}
	if expireAfter <= 0 {
		return ReviewSLA{}, fmt.Errorf("review expiry %s must be positive", expireAfter)
	}
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		return ReviewSLA{}, fmt.Errorf("review time zone %q: %w", timezone, err)
	}
	start, err := clockMinutes(workdayStart)
	if err != nil {
		return ReviewSLA{}, fmt.Errorf("workday start: %w", err)
	}
	end, err := clockMinutes(workdayEnd)
	if err != nil {
		return ReviewSLA{}, fmt.Errorf("workday end: %w", err)
	}
	if start >= end {
		return ReviewSLA{}, fmt.Errorf("workday start %s must be before its end %s", workdayStart, workdayEnd)
	}
	return ReviewSLA{
		ReminderAfter: reminderAfter, ExpireAfter: expireAfter, ResendAfter: DefaultExpiryResendAfter, MaxResends: DefaultExpiryMaxResends,
		loc: loc, startMin: start, endMin: end,
	}, nil
}

// clockMinutes parses "HH:MM" into minutes after midnight.
func clockMinutes(s string) (int, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, fmt.Errorf("%q is not HH:MM", s)
	}
	return t.Hour()*60 + t.Minute(), nil
}

// reminderDue is the instant, counted from heldAt, at which ReminderAfter of working time has passed.
func (s ReviewSLA) reminderDue(heldAt time.Time) time.Time {
	cur := heldAt.In(s.loc)
	remaining := s.ReminderAfter
	for {
		open, closing := s.workday(cur)
		switch {
		case cur.Weekday() == time.Saturday || cur.Weekday() == time.Sunday:
			cur = s.nextDayStart(cur)
			continue
		case cur.Before(open):
			cur = open
		case !cur.Before(closing):
			cur = s.nextDayStart(cur)
			continue
		}
		if left := closing.Sub(cur); remaining > left {
			remaining -= left
			cur = s.nextDayStart(cur)
			continue
		}
		return cur.Add(remaining)
	}
}

// workday is the opening and closing instant of the working day that cur falls on.
func (s ReviewSLA) workday(cur time.Time) (time.Time, time.Time) {
	y, m, d := cur.Date()
	return time.Date(y, m, d, s.startMin/60, s.startMin%60, 0, 0, s.loc), time.Date(y, m, d, s.endMin/60, s.endMin%60, 0, 0, s.loc)
}

// nextDayStart is the opening of the calendar day after cur's (whether or not it is a working day).
func (s ReviewSLA) nextDayStart(cur time.Time) time.Time {
	y, m, d := cur.Date()
	return time.Date(y, m, d+1, s.startMin/60, s.startMin%60, 0, 0, s.loc)
}

// WithReviewSLA makes the monitor enforce the review SLA of HELD sagas (see ReviewTick). Without
// it the monitor never touches a HELD saga.
func WithReviewSLA(sla ReviewSLA) TimeoutOption {
	return func(m *TimeoutMonitor) { m.sla = &sla }
}

// ReviewTick applies the review SLA to every HELD saga and returns how many operator reminders and
// automatic rejections this call queued. It does nothing without WithReviewSLA. A saga that fails
// is logged and skipped; the first error is returned after the rest were tried.
//
// Like Tick it is safe on several replicas and repeated: each saga is re-read under SELECT ... FOR
// UPDATE and the reminder and the rejection are each marked in the saga's history in the same
// transaction that logs or queues them, so a replica that loses the race finds the mark and does
// nothing. The saga stays HELD until Order Management answers the rejection (the answer is handled
// like a person's: HandleOrderReviewed), so a decision that races the expiry is settled by Order
// Management's row lock, not here.
func (m *TimeoutMonitor) ReviewTick(ctx context.Context) (reminded, expired int, err error) {
	if m.sla == nil {
		return 0, 0, nil
	}
	cursor := firstHeldCursor
	for {
		page, lerr := m.repo.ListHeld(ctx, cursor, reviewBatch)
		if lerr != nil {
			return reminded, expired, firstError(err, lerr)
		}
		for _, s := range page {
			cursor = s.ID
			if !m.reviewDue(s) {
				continue
			}
			r, e, rerr := m.review(ctx, s.ID)
			if rerr != nil {
				slog.ErrorContext(ctx, "Failed to apply the credit review SLA to a held saga", "sagaId", s.ID, "error", rerr)
				err = firstError(err, rerr)
				continue
			}
			reminded += r
			expired += e
		}
		if len(page) < reviewBatch {
			return reminded, expired, err
		}
	}
}

// firstError keeps the first non-nil error.
func firstError(first, next error) error {
	if first != nil {
		return first
	}
	return next
}

// reviewAction is what the SLA asks of a held saga now.
type reviewAction int

const (
	reviewNothing reviewAction = iota
	reviewRemind
	reviewExpire
	reviewResend // the expiry command got no answer: send it again
	reviewStuck  // ... and the re-sends got none either: alert once
)

// reviewDue reports, without a lock, whether the saga needs the SLA now (cheap filter: the sweep
// runs every tick and most held sagas are not due).
func (m *TimeoutMonitor) reviewDue(s *domain.SagaInstance) bool {
	return m.reviewAction(s) != reviewNothing
}

// reviewAction decides from the saga's history and the clock: nothing once the rejection was
// requested; the rejection when ExpireAfter has passed since the hold; else the reminder when
// ReminderAfter of working time has passed and none was logged.
func (m *TimeoutMonitor) reviewAction(s *domain.SagaInstance) reviewAction {
	if s.Status != domain.SagaStatusHeld {
		return reviewNothing
	}
	entries := historyEntries(s.History)
	if hasHistoryEvent(entries, domain.HistoryCreditReviewExpiryRequested) {
		return m.expiryFollowUp(s, entries)
	}
	held := heldSince(s, entries)
	now := m.now()
	if !now.Before(held.Add(m.sla.ExpireAfter)) {
		return reviewExpire
	}
	if !hasHistoryEvent(entries, domain.HistoryCreditReviewReminded) && !now.Before(m.sla.reminderDue(held)) {
		return reviewRemind
	}
	return reviewNothing
}

// expiryFollowUp decides what a saga still HELD after the expiry command was queued needs: Order
// Management normally answers within seconds, so a saga that is still HELD ResendAfter after the
// command (or its last re-send) did not get it (dead-lettered, lost). The command is re-sent up to
// MaxResends times (Order Management's review is idempotent), then the saga is reported once.
func (m *TimeoutMonitor) expiryFollowUp(s *domain.SagaInstance, entries []map[string]any) reviewAction {
	if hasHistoryEvent(entries, domain.HistoryCreditReviewExpiryStuck) {
		return reviewNothing
	}
	last := s.CreatedAt
	if t, ok := lastEventTime(entries, domain.HistoryCreditReviewExpiryRequested, domain.HistoryCreditReviewExpiryResent); ok {
		last = t
	}
	if m.now().Before(last.Add(m.sla.ResendAfter)) {
		return reviewNothing
	}
	if countHistoryEvents(entries, domain.HistoryCreditReviewExpiryResent) < m.sla.MaxResends {
		return reviewResend
	}
	return reviewStuck
}

// expiryCommand is the review command of the automatic rejection: the one a person's rejection is.
// It carries no user, so Order Management audits it as the system, not as the customer who
// started the saga.
func expiryCommand(ctx context.Context, orderID, ref string) domain.OutboxEvent {
	cmd, _ := json.Marshal(map[string]any{"orderId": orderID, "decision": orderDecisionRejected, "reason": domain.ExpiryReason(ref)})
	return newOutboxEvent(ctx, rabbitmq.CmdOrderManagementReview, cmd, "")
}

// review applies the SLA to one saga under its row lock, re-deciding from the locked row (a
// decision, another replica or an earlier tick may have got there first).
func (m *TimeoutMonitor) review(ctx context.Context, id string) (reminded, expired int, err error) {
	err = m.tm.Run(ctx, func(ctx context.Context) error {
		saga, gerr := m.repo.GetForUpdate(ctx, id)
		if gerr != nil || saga == nil || saga.OrderID == nil {
			return gerr
		}
		now := m.now().UTC()
		held := heldSince(saga, historyEntries(saga.History))
		attrs := append(referralLogAttrs(saga, *saga.OrderID), "heldSince", held, "expiresAt", held.Add(m.sla.ExpireAfter))
		switch m.reviewAction(saga) {
		case reviewRemind:
			saga.History = appendHistory(saga.History, map[string]any{"at": now, "event": domain.HistoryCreditReviewReminded, "orderId": *saga.OrderID})
			saga.UpdatedAt = now
			if uerr := m.repo.Update(ctx, saga, nil); uerr != nil {
				return uerr
			}
			slog.WarnContext(ctx, domain.OperatorReminderLogMessage, attrs...)
			reminded = 1
		case reviewExpire:
			ref, rerr := newExpiryRef()
			if rerr != nil {
				return rerr
			}
			saga.History = appendHistory(saga.History, map[string]any{"at": now, "event": domain.HistoryCreditReviewExpiryRequested, "orderId": *saga.OrderID, "ref": ref})
			saga.UpdatedAt = now
			if uerr := m.repo.Update(ctx, saga, []domain.OutboxEvent{expiryCommand(ctx, *saga.OrderID, ref)}); uerr != nil {
				return uerr
			}
			slog.WarnContext(ctx, domain.OperatorExpiryLogMessage, attrs...)
			expired = 1
		case reviewResend:
			saga.History = appendHistory(saga.History, map[string]any{"at": now, "event": domain.HistoryCreditReviewExpiryResent, "orderId": *saga.OrderID})
			saga.UpdatedAt = now
			ref := expiryRef(historyEntries(saga.History))
			if uerr := m.repo.Update(ctx, saga, []domain.OutboxEvent{expiryCommand(ctx, *saga.OrderID, ref)}); uerr != nil {
				return uerr
			}
			slog.WarnContext(ctx, domain.OperatorExpiryResentLogMessage, attrs...)
		case reviewStuck:
			saga.History = appendHistory(saga.History, map[string]any{"at": now, "event": domain.HistoryCreditReviewExpiryStuck, "orderId": *saga.OrderID})
			saga.UpdatedAt = now
			if uerr := m.repo.Update(ctx, saga, nil); uerr != nil {
				return uerr
			}
			slog.ErrorContext(ctx, domain.OperatorExpiryStuckLogMessage, attrs...)
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return reminded, expired, nil
}

// newExpiryRef is the random, unguessable ref of one expiry request (see domain.ExpiryReason).
// It fails rather than return a guessable (all-zero) ref when the entropy source fails.
func newExpiryRef() (string, error) {
	b := make([]byte, 8)
	if _, err := randRead(b); err != nil {
		return "", fmt.Errorf("expiry ref: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// randRead is crypto/rand.Read, a seam for the test of its failure.
var randRead = rand.Read

// expiryRef is the ref stored in the saga's expiry mark ("" when there is no mark or it has no ref).
func expiryRef(entries []map[string]any) string {
	for _, e := range entries {
		if e["event"] == domain.HistoryCreditReviewExpiryRequested {
			ref, _ := e["ref"].(string)
			return ref
		}
	}
	return ""
}

// historyEntries decodes a saga's history (a JSON array; nil or unreadable counts as empty).
func historyEntries(history json.RawMessage) []map[string]any {
	var entries []map[string]any
	_ = json.Unmarshal(history, &entries)
	return entries
}

// hasHistoryEvent reports whether an entry of the history has the event name.
func hasHistoryEvent(entries []map[string]any, event string) bool {
	for _, e := range entries {
		if e["event"] == event {
			return true
		}
	}
	return false
}

// countHistoryEvents counts the entries of the history with the event name.
func countHistoryEvents(entries []map[string]any, event string) int {
	n := 0
	for _, e := range entries {
		if e["event"] == event {
			n++
		}
	}
	return n
}

// lastEventTime is the time of the newest entry whose event is one of the names.
func lastEventTime(entries []map[string]any, events ...string) (time.Time, bool) {
	var last time.Time
	found := false
	for _, e := range entries {
		at, ok := e["at"].(string)
		if !ok || !slices.Contains(events, fmt.Sprint(e["event"])) {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, at); err == nil && (!found || t.After(last)) {
			last, found = t, true
		}
	}
	return last, found
}

// heldSince is when the saga became HELD: the time of its newest credit-review-held history entry,
// else its creation (a saga without the entry cannot be HELD by this code; the older time is the
// safe side for a person waiting).
func heldSince(s *domain.SagaInstance, entries []map[string]any) time.Time {
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i]["event"] != domain.HistoryCreditReviewHeld {
			continue
		}
		if at, ok := entries[i]["at"].(string); ok {
			if t, err := time.Parse(time.RFC3339Nano, at); err == nil {
				return t
			}
		}
	}
	return s.CreatedAt
}
