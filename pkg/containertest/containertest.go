// Package containertest is the one place the Go tests start throw-away Postgres and RabbitMQ
// containers. Every container it starts is labelled with a per-run id and is terminated on every
// exit path of the test (pass, fail, panic), so a failed or interrupted run does not leave
// containers behind on the shared host. It is imported only from _test.go files.
//
// Two entry points cover the two lifetimes:
//
//   - Run wraps a package's TestMain: containers started by the setup function live for the whole
//     package run and are terminated before Run returns, so before os.Exit.
//   - PostgresT and RabbitMQT start a container for one test and terminate it when the test ends.
//
// Containers are labelled tmf.test-run=<id>. The id is TMF_TEST_RUN_ID when set, so a caller can
// remove only its own leftovers; otherwise it is random per process.
package containertest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"
	tcRabbitmq "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
)

const (
	// RunLabel is the container label that carries the run id.
	RunLabel = "tmf.test-run"
	// RunIDEnv names the environment variable that fixes the run id.
	RunIDEnv = "TMF_TEST_RUN_ID"

	postgresImage = "postgres:15"
	rabbitImage   = "rabbitmq:3.12-management"

	// terminateTimeout bounds the cleanup of one container, so a hung runtime cannot stall exit.
	terminateTimeout = 30 * time.Second
)

var (
	runIDOnce sync.Once
	runID     string
)

// RunID is the id that labels this process's containers: TMF_TEST_RUN_ID, or a random one.
func RunID() string {
	runIDOnce.Do(func() {
		if runID = os.Getenv(RunIDEnv); runID == "" {
			runID = uuid.NewString()
		}
	})
	return runID
}

func labels() testcontainers.ContainerCustomizer {
	return testcontainers.WithLabels(map[string]string{RunLabel: RunID()})
}

// Terminable is what cleanup needs of a container; every testcontainers container satisfies it.
type Terminable interface {
	Terminate(ctx context.Context, opts ...testcontainers.TerminateOption) error
}

// Runner is *testing.M.
type Runner interface{ Run() int }

// RunnerFunc adapts a function to Runner, for a TestMain that needs more around m.Run than the
// containers (a fixture that lives exactly as long as the tests).
type RunnerFunc func() int

// Run calls f.
func (f RunnerFunc) Run() int { return f() }

// Session tracks the containers started for one package run and terminates them together.
type Session struct {
	mu      sync.Mutex
	tracked []Terminable
}

// Track registers c for Cleanup. Register a container even when its Run call returned an error:
// testcontainers may still hand back the started container.
func (s *Session) Track(c Terminable) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tracked = append(s.tracked, c)
}

// Cleanup terminates every tracked container, newest first, and reports every failure. Each
// container is forgotten once terminated, so Cleanup is safe to call twice.
func (s *Session) Cleanup(ctx context.Context) error {
	s.mu.Lock()
	tracked := s.tracked
	s.tracked = nil
	s.mu.Unlock()
	var errs []error
	for i := len(tracked) - 1; i >= 0; i-- {
		cctx, cancel := context.WithTimeout(ctx, terminateTimeout)
		if err := tracked[i].Terminate(cctx); err != nil {
			errs = append(errs, err)
		}
		cancel()
	}
	return errors.Join(errs...)
}

// Postgres starts a labelled Postgres container and returns its connection URL. opts customise
// the container (for example a stricter wait strategy) and come after the defaults.
func (s *Session) Postgres(ctx context.Context, db, user, password string, opts ...testcontainers.ContainerCustomizer) (string, error) {
	c, err := startPostgres(ctx, db, user, password, opts)
	if c != nil {
		s.Track(c)
	}
	if err != nil {
		return "", fmt.Errorf("start postgres: %w", err)
	}
	return postgresURL(ctx, c)
}

// RabbitMQ starts a labelled RabbitMQ container (with the management plugin) and returns its AMQP
// URL and the base URL of its management API.
func (s *Session) RabbitMQ(ctx context.Context) (amqpURL, mgmtURL string, err error) {
	c, err := startRabbitMQ(ctx)
	if c != nil {
		s.Track(c)
	}
	if err != nil {
		return "", "", fmt.Errorf("start rabbitmq: %w", err)
	}
	return rabbitURLs(ctx, c)
}

// Run is TestMain's body: it calls setup to start containers, runs the tests, terminates every
// container the session tracked, and returns the exit code for os.Exit. Cleanup runs when setup
// fails, when a test fails and when the tests panic (the panic continues after cleanup).
//
//	func TestMain(m *testing.M) {
//		os.Exit(containertest.Run(m, func(ctx context.Context, s *containertest.Session) (err error) {
//			dbURL, err = s.Postgres(ctx, "app", "app", "app")
//			return err
//		}))
//	}
func Run(m Runner, setup func(ctx context.Context, s *Session) error) int {
	ctx := context.Background()
	s := &Session{}
	defer func() {
		if err := s.Cleanup(ctx); err != nil {
			slog.Error("containertest: cleanup failed", "error", err)
		}
	}()
	if err := setup(ctx, s); err != nil {
		slog.Error("containertest: setup failed", "error", err)
		return 1
	}
	return m.Run()
}

// CleanupOn terminates c when t ends, whether it passed, failed or panicked. Call it before
// checking the error of the call that started c.
func CleanupOn(t testing.TB, c Terminable) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), terminateTimeout)
		defer cancel()
		if err := c.Terminate(ctx); err != nil {
			t.Errorf("containertest: terminate: %v", err)
		}
	})
}

// PostgresT starts a Postgres container for t alone and returns its connection URL.
func PostgresT(t testing.TB, db, user, password string, opts ...testcontainers.ContainerCustomizer) string {
	t.Helper()
	ctx := context.Background()
	c, err := startPostgres(ctx, db, user, password, opts)
	if c != nil {
		CleanupOn(t, c)
	}
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	url, err := postgresURL(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	return url
}

// RabbitMQT starts a RabbitMQ container for t alone and returns its AMQP and management URLs.
func RabbitMQT(t testing.TB) (amqpURL, mgmtURL string) {
	t.Helper()
	ctx := context.Background()
	c, err := startRabbitMQ(ctx)
	if c != nil {
		CleanupOn(t, c)
	}
	if err != nil {
		t.Fatalf("start rabbitmq: %v", err)
	}
	amqpURL, mgmtURL, err = rabbitURLs(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	return amqpURL, mgmtURL
}

// pgContainer and mqContainer are what the helpers need of the containers they start; the
// seams below let the tests drive every failure path without a container runtime.
type pgContainer interface {
	Terminable
	ConnectionString(ctx context.Context, args ...string) (string, error)
}

type mqContainer interface {
	Terminable
	AmqpURL(ctx context.Context) (string, error)
	HttpURL(ctx context.Context) (string, error)
}

var (
	startPostgres = realStartPostgres
	startRabbitMQ = realStartRabbitMQ
)

// realStartPostgres returns a nil container (not a typed nil) when nothing was started.
func realStartPostgres(ctx context.Context, db, user, password string, opts []testcontainers.ContainerCustomizer) (pgContainer, error) {
	c, err := postgres.Run(ctx, postgresImage, append([]testcontainers.ContainerCustomizer{
		postgres.WithDatabase(db),
		postgres.WithUsername(user),
		postgres.WithPassword(password),
		postgres.BasicWaitStrategies(),
		labels(),
	}, opts...)...)
	if c == nil {
		return nil, err
	}
	return c, err
}

func postgresURL(ctx context.Context, c pgContainer) (string, error) {
	url, err := c.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		return "", fmt.Errorf("postgres connection string: %w", err)
	}
	return url, nil
}

func realStartRabbitMQ(ctx context.Context) (mqContainer, error) {
	c, err := tcRabbitmq.Run(ctx, rabbitImage,
		tcRabbitmq.WithAdminUsername("guest"),
		tcRabbitmq.WithAdminPassword("guest"),
		labels())
	if c == nil {
		return nil, err
	}
	return c, err
}

func rabbitURLs(ctx context.Context, c mqContainer) (amqpURL, mgmtURL string, err error) {
	if amqpURL, err = c.AmqpURL(ctx); err != nil {
		return "", "", fmt.Errorf("rabbitmq amqp url: %w", err)
	}
	if mgmtURL, err = c.HttpURL(ctx); err != nil {
		return "", "", fmt.Errorf("rabbitmq management url: %w", err)
	}
	return amqpURL, mgmtURL, nil
}
