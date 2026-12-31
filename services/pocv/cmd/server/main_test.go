package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"tmf/pkg/dbpool"
	"tmf/services/pocv/internal/app"
	"tmf/services/pocv/internal/usecase"
)

func testLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, nil)), &buf
}

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func swapRunApp(t *testing.T, fn func(context.Context, app.Config) error) {
	t.Helper()
	old := runApp
	runApp = fn
	t.Cleanup(func() { runApp = old })
}

func TestRun_UsesEnvironmentOverrides(t *testing.T) {
	var got app.Config
	swapRunApp(t, func(_ context.Context, cfg app.Config) error { got = cfg; return nil })
	logger, buf := testLogger()

	err := run(context.Background(), env(map[string]string{
		"DATABASE_URL": "postgres://db/override",
		"RABBITMQ_URL": "amqp://mq/override",
		"HTTP_PORT":    "9099",
	}), logger)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.DatabaseURL != "postgres://db/override" || got.RabbitMQURL != "amqp://mq/override" || got.HealthPort != "9099" {
		t.Fatalf("env overrides not applied: %+v", got)
	}
	if !strings.Contains(buf.String(), "POCV Service Stopped.") {
		t.Fatalf("missing stop log: %s", buf.String())
	}
}

func TestRun_AppliesPoolSettingsFromEnvironment(t *testing.T) {
	var got app.Config
	swapRunApp(t, func(_ context.Context, cfg app.Config) error { got = cfg; return nil })
	logger, _ := testLogger()

	err := run(context.Background(), env(map[string]string{
		"DB_MAX_OPEN_CONNS":     "20",
		"DB_MAX_IDLE_CONNS":     "4",
		"DB_CONN_MAX_LIFETIME":  "10m",
		"DB_CONN_MAX_IDLE_TIME": "1m",
	}), logger)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := dbpool.Config{MaxOpenConns: 20, MaxIdleConns: 4, ConnMaxLifetime: 10 * time.Minute, ConnMaxIdleTime: time.Minute}
	if got.DBPool != want {
		t.Fatalf("DBPool = %+v, want %+v", got.DBPool, want)
	}
}

func TestRun_RejectsAnInvalidPoolSetting(t *testing.T) {
	swapRunApp(t, func(context.Context, app.Config) error { t.Fatal("must not start"); return nil })
	logger, buf := testLogger()

	err := run(context.Background(), env(map[string]string{"DB_MAX_OPEN_CONNS": "1"}), logger)
	if err == nil || !strings.Contains(err.Error(), "invalid DB_MAX_OPEN_CONNS") {
		t.Fatalf("got %v, want an invalid DB_MAX_OPEN_CONNS error", err)
	}
	if !strings.Contains(buf.String(), "invalid DB_MAX_OPEN_CONNS") {
		t.Fatalf("missing log: %s", buf.String())
	}
}

func TestRun_KeepsDefaultsWithoutEnvironment(t *testing.T) {
	var got app.Config
	swapRunApp(t, func(_ context.Context, cfg app.Config) error { got = cfg; return nil })
	logger, _ := testLogger()

	if err := run(context.Background(), env(nil), logger); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The SLA holds a *time.Location, which every load makes anew: TestRun_ReviewSLA checks it.
	want := app.DefaultConfig()
	got.ReviewSLA, want.ReviewSLA = usecase.ReviewSLA{}, usecase.ReviewSLA{}
	if got != want {
		t.Fatalf("expected defaults, got %+v", got)
	}
}

// A set-but-empty HTTP_PORT means "use the default" in every service, not a startup error.
func TestRun_EmptyHTTPPortUsesTheDefault(t *testing.T) {
	var got app.Config
	swapRunApp(t, func(_ context.Context, cfg app.Config) error { got = cfg; return nil })
	logger, _ := testLogger()

	if err := run(context.Background(), env(map[string]string{"HTTP_PORT": ""}), logger); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.HealthPort != app.DefaultConfig().HealthPort {
		t.Fatalf("HealthPort = %q, want the default %q", got.HealthPort, app.DefaultConfig().HealthPort)
	}
}

func TestRun_AcceptsPortBounds(t *testing.T) {
	for _, ok := range []string{"1", "9090", "65535"} {
		var got app.Config
		swapRunApp(t, func(_ context.Context, cfg app.Config) error { got = cfg; return nil })
		logger, _ := testLogger()
		if err := run(context.Background(), env(map[string]string{"HTTP_PORT": ok}), logger); err != nil || got.HealthPort != ok {
			t.Fatalf("HTTP_PORT=%q: got %q, %v", ok, got.HealthPort, err)
		}
	}
}

func TestRun_RejectsInvalidHTTPPortBeforeStarting(t *testing.T) {
	swapRunApp(t, func(context.Context, app.Config) error { t.Fatal("must not start"); return nil })
	for _, bad := range []string{"0", "-1", "65536", "99999", "http", "80.5", " 80"} {
		logger, buf := testLogger()
		err := run(context.Background(), env(map[string]string{"HTTP_PORT": bad}), logger)
		if err == nil || !strings.Contains(err.Error(), "invalid HTTP_PORT") {
			t.Fatalf("HTTP_PORT=%q: got %v, want an invalid HTTP_PORT error", bad, err)
		}
		if !strings.Contains(buf.String(), "invalid HTTP_PORT") {
			t.Fatalf("HTTP_PORT=%q: missing log: %s", bad, buf.String())
		}
	}
}

func TestRun_ReturnsAndLogsServiceError(t *testing.T) {
	boom := errors.New("boom")
	swapRunApp(t, func(context.Context, app.Config) error { return boom })
	logger, buf := testLogger()

	if err := run(context.Background(), env(nil), logger); !errors.Is(err, boom) {
		t.Fatalf("expected boom, got %v", err)
	}
	if !strings.Contains(buf.String(), "POCV Service failed") {
		t.Fatalf("missing failure log: %s", buf.String())
	}
}

func swapExit(t *testing.T) *[]int {
	t.Helper()
	var codes []int
	old := osExit
	osExit = func(c int) { codes = append(codes, c) }
	t.Cleanup(func() { osExit = old })
	return &codes
}

func TestMain_ExitsNonZeroOnFailure(t *testing.T) {
	codes := swapExit(t)
	swapRunApp(t, func(context.Context, app.Config) error { return errors.New("boom") })

	main()

	if len(*codes) != 1 || (*codes)[0] != 1 {
		t.Fatalf("expected exit(1), got %v", *codes)
	}
}

func TestMain_DoesNotExitOnSuccess(t *testing.T) {
	codes := swapExit(t)
	swapRunApp(t, func(context.Context, app.Config) error { return nil })

	main()

	if len(*codes) != 0 {
		t.Fatalf("expected no exit, got %v", *codes)
	}
}

func TestRun_SagaTimeoutFromEnvironment(t *testing.T) {
	var got app.Config
	swapRunApp(t, func(_ context.Context, cfg app.Config) error { got = cfg; return nil })
	logger, _ := testLogger()

	err := run(context.Background(), env(map[string]string{
		"SAGA_TIMEOUT":          "90s",
		"SAGA_TIMEOUT_INTERVAL": "5s",
	}), logger)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.SagaTimeout != 90*time.Second || got.TimeoutInterval != 5*time.Second {
		t.Fatalf("timeout env not applied: %+v", got)
	}
}

func TestRun_CompensationMaxAttempts(t *testing.T) {
	var got app.Config
	swapRunApp(t, func(_ context.Context, cfg app.Config) error { got = cfg; return nil })
	logger, _ := testLogger()
	if err := run(context.Background(), env(nil), logger); err != nil || got.CompensationMaxAttempts != 3 {
		t.Fatalf("default = %d, %v; want 3", got.CompensationMaxAttempts, err)
	}
	if err := run(context.Background(), env(map[string]string{"SAGA_COMPENSATION_MAX_ATTEMPTS": "5"}), logger); err != nil || got.CompensationMaxAttempts != 5 {
		t.Fatalf("env = %d, %v; want 5", got.CompensationMaxAttempts, err)
	}
}

func TestRun_RejectsInvalidCompensationMaxAttempts(t *testing.T) {
	swapRunApp(t, func(context.Context, app.Config) error { t.Fatal("must not start"); return nil })
	for _, v := range []string{"many", "0", "-2"} {
		logger, buf := testLogger()
		if err := run(context.Background(), env(map[string]string{"SAGA_COMPENSATION_MAX_ATTEMPTS": v}), logger); err == nil {
			t.Fatalf("%q: expected an error", v)
		}
		if !strings.Contains(buf.String(), "want an integer of at least 1") {
			t.Fatalf("%q: missing log: %s", v, buf.String())
		}
	}
}

func TestRun_RejectsInvalidSagaTimeout(t *testing.T) {
	swapRunApp(t, func(context.Context, app.Config) error { t.Fatal("must not start"); return nil })
	for _, c := range []struct{ name, val, want string }{
		{"SAGA_TIMEOUT", "soon", `invalid SAGA_TIMEOUT "soon": want a positive duration such as 5m`},
		{"SAGA_TIMEOUT", "-1m", `invalid SAGA_TIMEOUT "-1m": want a positive duration such as 5m`},
		{"SAGA_TIMEOUT", "0", `invalid SAGA_TIMEOUT "0": want a positive duration such as 5m`},
		{"SAGA_TIMEOUT_INTERVAL", "0s", `invalid SAGA_TIMEOUT_INTERVAL "0s": want a positive duration such as 30s`},
	} {
		logger, buf := testLogger()
		err := run(context.Background(), env(map[string]string{c.name: c.val}), logger)
		if err == nil || err.Error() != c.want {
			t.Fatalf("%s=%s: got %v, want %q", c.name, c.val, err, c.want)
		}
		if !strings.Contains(buf.String(), "want a positive duration") {
			t.Fatalf("%s=%s: missing log: %s", c.name, c.val, buf.String())
		}
	}
}

func TestRun_OutboxRetentionFromEnvironment(t *testing.T) {
	var got app.Config
	swapRunApp(t, func(_ context.Context, cfg app.Config) error { got = cfg; return nil })
	logger, _ := testLogger()

	if err := run(context.Background(), env(nil), logger); err != nil || got.OutboxRetention != 168*time.Hour {
		t.Fatalf("default = %v, %v; want 168h", got.OutboxRetention, err)
	}
	if err := run(context.Background(), env(map[string]string{"POCV_OUTBOX_RETENTION": "36h"}), logger); err != nil || got.OutboxRetention != 36*time.Hour {
		t.Fatalf("env = %v, %v; want 36h", got.OutboxRetention, err)
	}
}

func TestRun_RejectsInvalidOutboxRetention(t *testing.T) {
	swapRunApp(t, func(context.Context, app.Config) error { t.Fatal("must not start"); return nil })
	for _, v := range []string{"soon", "0s", "-1h", "7"} {
		logger, buf := testLogger()
		err := run(context.Background(), env(map[string]string{"POCV_OUTBOX_RETENTION": v}), logger)
		if err == nil || !strings.Contains(err.Error(), "POCV_OUTBOX_RETENTION") {
			t.Fatalf("%q: got %v, want an error naming POCV_OUTBOX_RETENTION", v, err)
		}
		if !strings.Contains(buf.String(), "want a positive duration") {
			t.Fatalf("%q: missing log: %s", v, buf.String())
		}
	}
}

func TestRun_ReviewSLA(t *testing.T) {
	var got app.Config
	swapRunApp(t, func(_ context.Context, cfg app.Config) error { got = cfg; return nil })
	logger, _ := testLogger()

	// Without environment the owner's policy applies: 4 working hours, 3 days.
	if err := run(context.Background(), env(nil), logger); err != nil {
		t.Fatal(err)
	}
	if !got.ReviewSLA.Enabled() || got.ReviewSLA.ReminderAfter != 4*time.Hour || got.ReviewSLA.ExpireAfter != 72*time.Hour {
		t.Fatalf("default SLA = %+v", got.ReviewSLA)
	}

	err := run(context.Background(), env(map[string]string{
		"CREDIT_REVIEW_REMINDER_AFTER": "2h",
		"CREDIT_REVIEW_EXPIRE_AFTER":   "48h",
		"CREDIT_REVIEW_TIMEZONE":       "UTC",
		"CREDIT_REVIEW_WORKDAY_START":  "08:00",
		"CREDIT_REVIEW_WORKDAY_END":    "18:00",
	}), logger)
	if err != nil {
		t.Fatal(err)
	}
	if got.ReviewSLA.ReminderAfter != 2*time.Hour || got.ReviewSLA.ExpireAfter != 48*time.Hour {
		t.Fatalf("SLA from env = %+v", got.ReviewSLA)
	}
}

func TestRun_RejectsAnInvalidReviewSLA(t *testing.T) {
	swapRunApp(t, func(context.Context, app.Config) error { t.Fatal("must not start"); return nil })
	for name, vars := range map[string]map[string]string{
		"reminder not a duration": {"CREDIT_REVIEW_REMINDER_AFTER": "soon"},
		"expiry not positive":     {"CREDIT_REVIEW_EXPIRE_AFTER": "0s"},
		"unknown zone":            {"CREDIT_REVIEW_TIMEZONE": "Mars/Olympus"},
		"workday start not time":  {"CREDIT_REVIEW_WORKDAY_START": "morning"},
		"workday reversed":        {"CREDIT_REVIEW_WORKDAY_START": "18:00", "CREDIT_REVIEW_WORKDAY_END": "09:00"},
	} {
		logger, buf := testLogger()
		if err := run(context.Background(), env(vars), logger); err == nil {
			t.Errorf("%s: expected an error", name)
		} else if !strings.Contains(buf.String(), "POCV Service failed") {
			t.Errorf("%s: failure not logged: %s", name, buf.String())
		}
	}
}
