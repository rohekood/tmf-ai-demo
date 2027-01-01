package main

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/qualification/internal/usecase"
)

// The retention settings must be positive Go durations: the service refuses to start otherwise,
// before it connects to anything.
func TestRun_RejectsAnInvalidSessionRetentionSetting(t *testing.T) {
	for _, c := range []struct{ name, key, value string }{
		{"grace not a duration", "QUALIFICATION_SESSION_GRACE", "a day"},
		{"grace not positive", "QUALIFICATION_SESSION_GRACE", "0s"},
		{"interval not a duration", "QUALIFICATION_SESSION_PRUNE_INTERVAL", "often"},
		{"interval not positive", "QUALIFICATION_SESSION_PRUNE_INTERVAL", "-1h"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := run(context.Background(), env(map[string]string{c.key: c.value}))
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.key)
		})
	}
}

// run starts the session retention job with the configured interval and waits for it to stop
// before it returns.
func TestRun_StartsAndStopsTheSessionRetentionJob(t *testing.T) {
	f := &fakes{}
	f.install(t)
	type started struct {
		job      *usecase.PruneSessions
		interval time.Duration
	}
	startedCh, stopped := make(chan started, 1), make(chan struct{})
	old := runSessionPruner
	runSessionPruner = func(ctx context.Context, job *usecase.PruneSessions, interval time.Duration) {
		startedCh <- started{job, interval}
		<-ctx.Done()
		close(stopped)
	}
	t.Cleanup(func() { runSessionPruner = old })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, env(map[string]string{
			"POSTGRES_URL": newDB(t), "REDIS_ADDR": "127.0.0.1:1",
			"QUALIFICATION_SESSION_PRUNE_INTERVAL": "7m",
		}))
	}()

	select {
	case s := <-startedCh:
		assert.NotNil(t, s.job)
		assert.Equal(t, 7*time.Minute, s.interval)
	case <-time.After(60 * time.Second):
		t.Fatal("the session retention job did not start")
	}
	cancel()
	require.NoError(t, <-done)
	select {
	case <-stopped:
	default:
		t.Fatal("run returned before the session retention job stopped")
	}
}

// With the real job, run deletes a session that expired longer ago than the grace period, at start
// and at every tick, and keeps one that is live or still inside the grace period.
func TestRun_DeletesSessionsExpiredLongerAgoThanTheGrace(t *testing.T) {
	f := &fakes{}
	f.install(t)
	url := newDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, env(map[string]string{
			"POSTGRES_URL": url, "REDIS_ADDR": "127.0.0.1:1",
			"QUALIFICATION_SESSION_GRACE": "1h", "QUALIFICATION_SESSION_PRUNE_INTERVAL": "100ms",
		}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()

	db, err := sql.Open("postgres", url)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	insert := func(id, expiredAgo string) {
		// The service migrates as it starts, so the insert is retried until the table exists.
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			_, err := db.Exec(`INSERT INTO qualification_sessions (id, address, qualified_offers, status, expires_at)
				VALUES ($1, '{"street":"Main St"}', '[]', 'QUALIFIED', (now() AT TIME ZONE 'UTC') - $2::interval)`, id, expiredAgo)
			if err == nil {
				return
			}
			require.True(t, time.Now().Before(deadline), "insert %s: %v", id, err)
		}
	}
	const oldID, graceID, liveID = "00000000-0000-0000-0000-0000000000d1", "00000000-0000-0000-0000-0000000000d2", "00000000-0000-0000-0000-0000000000d3"
	insert(liveID, "-1 hour")
	insert(graceID, "30 minutes")
	insert(oldID, "2 hours")
	exists := func(id string) (n int) {
		require.NoError(t, db.QueryRow(`SELECT count(*) FROM qualification_sessions WHERE id = $1`, id).Scan(&n))
		return n
	}
	require.Eventually(t, func() bool { return exists(oldID) == 0 }, 30*time.Second, 100*time.Millisecond, "the long-expired session was not deleted")
	assert.Equal(t, 1, exists(graceID), "a session inside the grace period is kept")
	assert.Equal(t, 1, exists(liveID), "a live session is kept")
}
