package worker

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tmf/services/pocv/internal/adapter/repository"
	pgmigrations "tmf/services/pocv/internal/infrastructure/postgres"

	"github.com/google/uuid"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// startPostgres runs a migrated Postgres container for the test. Unlike the SQLite tests above it
// has real row locks, which is what FOR UPDATE SKIP LOCKED needs to be observable.
func startPostgres(t *testing.T) *gorm.DB {
	t.Helper()
	ctx := context.Background()
	var pg *tcpostgres.PostgresContainer
	// The first start in a package can hit the previous package's reaper still being removed.
	err := retryReaperRace(startAttempts, func() error {
		var runErr error
		pg, runErr = tcpostgres.Run(ctx, "postgres:15",
			tcpostgres.WithDatabase("testdb"),
			tcpostgres.WithUsername("postgres"),
			tcpostgres.WithPassword("postgres"),
			testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).WithStartupTimeout(30*time.Second)),
		)
		return runErr
	})
	if err != nil {
		t.Fatalf("cannot start postgres: %v", err)
	}
	t.Cleanup(func() { _ = pg.Terminate(ctx) })
	connStr, err := pg.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		t.Fatalf("connection string: %v", err)
	}
	if err := pgmigrations.Migrate(connStr); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	db, err := gorm.Open(gormPostgres.Open(connStr), &gorm.Config{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return db
}

func seedPending(t *testing.T, db *gorm.DB, n int) []repository.OutboxEventModel {
	t.Helper()
	base := time.Now().UTC().Add(-time.Hour)
	events := make([]repository.OutboxEventModel, n)
	for i := range events {
		events[i] = repository.OutboxEventModel{
			ID: uuid.New(), Topic: fmt.Sprintf("t%d", i), Payload: []byte(`{}`), Status: repository.StatusPending,
			CreatedAt: base.Add(time.Duration(i) * time.Second),
		}
		if err := db.Create(&events[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	return events
}

func statusOf(t *testing.T, db *gorm.DB, id uuid.UUID) string {
	t.Helper()
	var m repository.OutboxEventModel
	if err := db.First(&m, "id = ?", id).Error; err != nil {
		t.Fatal(err)
	}
	return m.Status
}

// While one worker is publishing a claimed event, a second worker polling the same table must
// skip it (FOR UPDATE SKIP LOCKED) instead of publishing it again. The first worker is held
// inside its publish, so the overlap is deterministic rather than timing dependent.
func TestOutboxWorker_ConcurrentWorkersDoNotDoublePublish(t *testing.T) {
	db := startPostgres(t)
	events := seedPending(t, db, 1)

	inPublish := make(chan struct{})
	release := make(chan struct{})
	var aCalls, bCalls atomic.Int32
	wA := NewOutboxWorker(db, &mockPublisher{publish: func(context.Context, string, string, any) error {
		aCalls.Add(1)
		close(inPublish)
		<-release
		return nil
	}}, "ex")
	wB := NewOutboxWorker(db, &mockPublisher{publish: func(context.Context, string, string, any) error {
		bCalls.Add(1)
		return nil
	}}, "ex")

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); wA.processBatch(context.Background()) }()
	<-inPublish

	// A holds the row lock: B must claim nothing and must not wait for the lock.
	bDone := make(chan struct{})
	go func() { defer close(bDone); wB.processBatch(context.Background()) }()
	select {
	case <-bDone:
	case <-time.After(5 * time.Second):
		t.Error("second worker blocked on a row the first one had claimed instead of skipping it")
	}
	if got := bCalls.Load(); got != 0 {
		t.Errorf("second worker published a row the first one had claimed (%d calls)", got)
	}
	if got := statusOf(t, db, events[0].ID); got != repository.StatusPending {
		t.Errorf("status while claimed = %s, want PENDING (committed only after the publish)", got)
	}

	close(release)
	wg.Wait()
	<-bDone
	if got := statusOf(t, db, events[0].ID); got != repository.StatusPublished {
		t.Errorf("status = %s, want PUBLISHED", got)
	}
	if aCalls.Load() != 1 || bCalls.Load() != 0 {
		t.Errorf("publishes: A=%d B=%d, want 1 and 0", aCalls.Load(), bCalls.Load())
	}
}

// A batch takes the oldest batchSize pending events, in created_at order, and leaves the rest.
func TestOutboxWorker_BatchKeepsLimitAndOrder(t *testing.T) {
	db := startPostgres(t)
	events := seedPending(t, db, batchSize+2)

	var published []string
	w := NewOutboxWorker(db, &mockPublisher{publish: func(_ context.Context, _, topic string, _ any) error {
		published = append(published, topic)
		return nil
	}}, "ex")
	w.processBatch(context.Background())

	if len(published) != batchSize {
		t.Fatalf("published %d events, want the limit %d", len(published), batchSize)
	}
	for i, topic := range published {
		if want := events[i].Topic; topic != want {
			t.Errorf("publish %d = %s, want %s (oldest first)", i, topic, want)
		}
	}
	for i, e := range events {
		want := repository.StatusPublished
		if i >= batchSize {
			want = repository.StatusPending
		}
		if got := statusOf(t, db, e.ID); got != want {
			t.Errorf("event %d status = %s, want %s", i, got, want)
		}
	}
}

// Without a table the claim query fails inside the transaction and nothing is published.
func TestOutboxWorker_ClaimErrorIsLogged(t *testing.T) {
	db, err := openSQLite("file:noclaim?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	called := false
	NewOutboxWorker(db, &mockPublisher{publish: func(context.Context, string, string, any) error {
		called = true
		return nil
	}}, "ex").processBatch(context.Background())
	if called {
		t.Error("published without a claimed batch")
	}
}

// A failed status save aborts the batch (rolled back, so the events are published again later)
// instead of being ignored.
func TestOutboxWorker_SaveErrorAbortsBatch(t *testing.T) {
	db := startPostgres(t)
	events := seedPending(t, db, 2)
	if err := db.Exec(`CREATE FUNCTION reject_update() RETURNS trigger AS $$
		BEGIN RAISE EXCEPTION 'update rejected'; END $$ LANGUAGE plpgsql;
		CREATE TRIGGER reject_update BEFORE UPDATE ON outbox_events
		FOR EACH ROW EXECUTE FUNCTION reject_update()`).Error; err != nil {
		t.Fatal(err)
	}

	calls := 0
	NewOutboxWorker(db, &mockPublisher{publish: func(context.Context, string, string, any) error {
		calls++
		return nil
	}}, "ex").processBatch(context.Background())

	if calls != 1 {
		t.Errorf("publishes = %d, want 1: the batch must stop at the failed save", calls)
	}
	for i, e := range events {
		if got := statusOf(t, db, e.ID); got != repository.StatusPending {
			t.Errorf("event %d status = %s, want PENDING after the rollback", i, got)
		}
	}
}
