package worker

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"tmf/services/pocv/internal/adapter/repository"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

func load(t *testing.T, db *gorm.DB, id uuid.UUID) repository.OutboxEventModel {
	t.Helper()
	var m repository.OutboxEventModel
	if err := db.First(&m, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	return m
}

func topicsOf(into *[]string) *mockPublisher {
	return &mockPublisher{publish: func(_ context.Context, _, topic string, _ any) error {
		*into = append(*into, topic)
		return nil
	}}
}

// Shutdown in the middle of a claimed batch: the publish in flight fails with the cancelled ctx.
// That row and the ones behind it must stay PENDING (not FAILED, no attempt burnt) so the next
// worker run publishes them; the row published before the cancel stays PUBLISHED.
func TestOutboxWorker_ShutdownMidBatchLeavesRestPending(t *testing.T) {
	db := startPostgres(t)
	events := seedPending(t, db, 4)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	w := NewOutboxWorker(db, &mockPublisher{publish: func(ctx context.Context, _, _ string, _ any) error {
		calls++
		if calls == 2 {
			cancel() // shutdown arrives while the second publish is in flight
			return ctx.Err()
		}
		return nil
	}}, "ex")
	w.processBatch(ctx)

	if calls != 2 {
		t.Errorf("publish calls = %d, want 2: the batch must stop once ctx is cancelled", calls)
	}
	want := []string{repository.StatusPublished, repository.StatusPending, repository.StatusPending, repository.StatusPending}
	for i, e := range events {
		got := load(t, db, e.ID)
		if got.Status != want[i] || got.Attempts != 0 || got.NextAttemptAt != nil {
			t.Errorf("event %d = %s attempts=%d next=%v, want %s, 0 attempts and no retry time",
				i, got.Status, got.Attempts, got.NextAttemptAt, want[i])
		}
	}

	// The next worker run (after restart) publishes exactly the rest, oldest first.
	var published []string
	NewOutboxWorker(db, topicsOf(&published), "ex").processBatch(context.Background())
	if strings.Join(published, ",") != "t1,t2,t3" {
		t.Errorf("next run published %v, want [t1 t2 t3]", published)
	}
	for i, e := range events {
		if got := statusOf(t, db, e.ID); got != repository.StatusPublished {
			t.Errorf("event %d status after the next run = %s, want PUBLISHED", i, got)
		}
	}
}

// Shutdown between two events (the publish in flight succeeded): it is committed as PUBLISHED and
// the next event is not even attempted.
func TestOutboxWorker_ShutdownBetweenEventsStopsBatch(t *testing.T) {
	db := startPostgres(t)
	events := seedPending(t, db, 3)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	NewOutboxWorker(db, &mockPublisher{publish: func(context.Context, string, string, any) error {
		calls++
		cancel()
		return nil
	}}, "ex").processBatch(ctx)

	if calls != 1 {
		t.Errorf("publish calls = %d, want 1", calls)
	}
	for i, want := range []string{repository.StatusPublished, repository.StatusPending, repository.StatusPending} {
		if got := statusOf(t, db, events[i].ID); got != want {
			t.Errorf("event %d status = %s, want %s", i, got, want)
		}
	}
	// A batch that starts on an already cancelled ctx publishes nothing.
	NewOutboxWorker(db, &mockPublisher{publish: func(context.Context, string, string, any) error {
		t.Error("published after shutdown")
		return nil
	}}, "ex").processBatch(ctx)
}

// A failed publish is retried with backoff: it is parked (not polled again before next_attempt_at,
// so no hot loop), does not block the rows behind it, and is published once it is due again.
func TestOutboxWorker_FailedEventRetriedWithBackoff(t *testing.T) {
	db := startPostgres(t)
	events := seedPending(t, db, 3) // events[0] is the poison row and the oldest
	fail := true
	var published []string
	w := NewOutboxWorker(db, &mockPublisher{publish: func(_ context.Context, _, topic string, _ any) error {
		published = append(published, topic)
		if topic == "t0" && fail {
			return errors.New("broker nack")
		}
		return nil
	}}, "ex")

	before := time.Now()
	w.processBatch(context.Background())
	poison := load(t, db, events[0].ID)
	if poison.Status != repository.StatusFailed || poison.Attempts != 1 || poison.NextAttemptAt == nil ||
		poison.NextAttemptAt.Before(before.Add(backoffBase-time.Second)) {
		t.Fatalf("poison row = %s attempts=%d next=%v, want FAILED, 1 attempt, retry ~%s ahead",
			poison.Status, poison.Attempts, poison.NextAttemptAt, backoffBase)
	}
	for _, e := range events[1:] {
		if got := statusOf(t, db, e.ID); got != repository.StatusPublished {
			t.Errorf("row behind the poison row = %s, want PUBLISHED (not blocked)", got)
		}
	}

	// Not due yet: the next polls leave it alone.
	published = nil
	w.processBatch(context.Background())
	w.processBatch(context.Background())
	if len(published) != 0 {
		t.Errorf("published %v before next_attempt_at: the row must not be polled in a loop", published)
	}

	// Due again and the broker recovered.
	fail = false
	if err := db.Model(&repository.OutboxEventModel{}).Where("id = ?", events[0].ID).
		Update("next_attempt_at", time.Now().Add(-time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	w.processBatch(context.Background())
	got := load(t, db, events[0].ID)
	if got.Status != repository.StatusPublished || got.NextAttemptAt != nil || got.ProcessedAt == nil {
		t.Errorf("retried row = %s next=%v processed=%v, want PUBLISHED with no retry time", got.Status, got.NextAttemptAt, got.ProcessedAt)
	}
}

// After maxAttempts failures the row is DEAD: terminal, never polled again, and reported.
func TestOutboxWorker_DeadAfterMaxAttempts(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	db := startPostgres(t)
	events := seedPending(t, db, 1)
	calls := 0
	w := NewOutboxWorker(db, &mockPublisher{publish: func(context.Context, string, string, any) error {
		calls++
		return errors.New("no route")
	}}, "ex")
	w.maxAttempts = 2
	w.backoff = func(int) time.Duration { return -time.Second } // always due again

	w.processBatch(context.Background())
	if got := load(t, db, events[0].ID); got.Status != repository.StatusFailed || got.Attempts != 1 {
		t.Fatalf("after 1 failure = %s attempts=%d, want FAILED/1", got.Status, got.Attempts)
	}
	w.processBatch(context.Background())
	got := load(t, db, events[0].ID)
	if got.Status != repository.StatusDead || got.Attempts != 2 || got.NextAttemptAt != nil {
		t.Fatalf("after 2 failures = %s attempts=%d next=%v, want DEAD/2/no retry time", got.Status, got.Attempts, got.NextAttemptAt)
	}
	w.processBatch(context.Background())
	w.processBatch(context.Background())
	if calls != 2 {
		t.Errorf("publish calls = %d, want 2: a DEAD row is never polled again", calls)
	}
	if !strings.Contains(buf.String(), `msg="POCV: outbox event is dead"`) {
		t.Errorf("dead transition not logged: %s", buf.String())
	}

	buf.Reset()
	w.reportDead(context.Background())
	for _, want := range []string{"level=ERROR", `msg="POCV: outbox has DEAD events"`, "dead_count=1"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("reportDead log missing %s: %s", want, buf.String())
		}
	}
}

func TestOutboxWorker_ReportDeadSilentWithoutDeadEvents(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	NewOutboxWorker(setupTestDB(t), &mockPublisher{}, "ex").reportDead(context.Background())
	if buf.Len() != 0 {
		t.Errorf("logged without DEAD events: %s", buf.String())
	}
}

func TestOutboxWorker_ReportDeadLogsCountError(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	db, err := openSQLite("file:nodead?mode=memory&cache=shared") // no outbox_events table
	if err != nil {
		t.Fatal(err)
	}
	NewOutboxWorker(db, &mockPublisher{}, "ex").reportDead(context.Background())
	if !strings.Contains(buf.String(), `msg="POCV: error counting DEAD outbox events"`) {
		t.Errorf("count error not logged: %s", buf.String())
	}
}

func TestRetryBackoff(t *testing.T) {
	for attempts, want := range map[int]time.Duration{1: 5 * time.Second, 2: 10 * time.Second, 3: 20 * time.Second, 6: 160 * time.Second, 7: backoffCap, 50: backoffCap} {
		if got := retryBackoff(attempts); got != want {
			t.Errorf("retryBackoff(%d) = %s, want %s", attempts, got, want)
		}
	}
}

// Start reports DEAD events when it starts and on every report tick.
func TestOutboxWorker_StartReportsDeadPeriodically(t *testing.T) {
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	db := setupTestDB(t)
	t.Cleanup(func() { db.Where("1 = 1").Delete(&repository.OutboxEventModel{}) })
	if err := db.Create(&repository.OutboxEventModel{ID: [16]byte{0xD1}, Topic: "t", Payload: []byte(`{}`), Status: repository.StatusDead, CreatedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	w := NewOutboxWorker(db, &mockPublisher{}, "ex")
	w.deadReportInterval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Start(ctx) }()
	// Poll under a deadline instead of sleeping: the report is at start plus one per tick.
	deadline := time.Now().Add(10 * time.Second)
	for logs.count("outbox has DEAD events") < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if n := logs.count("outbox has DEAD events"); n < 2 {
		t.Errorf("DEAD reported %d times, want at least 2 (start + tick): %s", n, logs.String())
	}
}

// syncBuffer is a log sink the test can read while the worker goroutine still writes to it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) count(sub string) int { return strings.Count(b.String(), sub) }
