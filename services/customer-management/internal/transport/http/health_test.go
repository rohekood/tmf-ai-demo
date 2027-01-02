package http

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	rabbitContainer "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var sharedDB *gorm.DB

func TestMain(m *testing.M) {
	_ = os.Unsetenv("XDG_RUNTIME_DIR")
	_ = os.Setenv("TESTCONTAINERS_RYUK_DISABLED", "true")

	ctx := context.Background()

	req := testcontainers.ContainerRequest{
		Image:        "postgres:15",
		Env:          map[string]string{"POSTGRES_USER": "test", "POSTGRES_PASSWORD": "password", "POSTGRES_DB": "testdb"},
		ExposedPorts: []string{"5432/tcp"},
		WaitingFor:   wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(3 * time.Minute),
	}

	postgresC, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: req,
		Started:          true,
	})
	if err != nil {
		log.Fatalf("failed to start postgres container: %v", err)
	}

	host, _ := postgresC.Host(ctx)
	port, _ := postgresC.MappedPort(ctx, "5432")
	dsn := fmt.Sprintf("host=%s user=test password=password dbname=testdb port=%s sslmode=disable TimeZone=UTC", host, port.Port())

	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
	if err != nil {
		log.Fatalf("failed to connect database: %v", err)
	}

	sharedDB = db

	code := m.Run()
	// os.Exit skips defers, so terminate the container explicitly.
	_ = postgresC.Terminate(ctx)
	os.Exit(code)
}

func TestMetricsHandler(t *testing.T) {
	handler := MetricsHandler()
	req := httptest.NewRequest("GET", "/metrics", nil)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestHealthHandler_ServeHTTP(t *testing.T) {
	db, _ := gorm.Open(postgres.Open("host=invalid"), &gorm.Config{})

	handler := NewHealthHandler(db, nil)

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusServiceUnavailable, rr.Code)

	var response map[string]any
	err := json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.Equal(t, "DOWN", response["status"])
}

type failWriter struct{}

func (f *failWriter) Header() http.Header {
	return make(http.Header)
}
func (f *failWriter) Write([]byte) (int, error) {
	return 0, assert.AnError
}
func (f *failWriter) WriteHeader(statusCode int) {}

func TestHealthHandler_ServeHTTP_UP(t *testing.T) {
	// Trigger the JSON encoding error using a custom ResponseWriter
	db, _ := gorm.Open(postgres.Open("host=invalid"), &gorm.Config{})
	handler := NewHealthHandler(db, nil)

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rr := &failWriter{}

	// This should trigger the slog.Error("failed to encode health response", ...) branch
	handler.ServeHTTP(rr, req)
}

func TestHealthHandler_ServeHTTP_DBConnected(t *testing.T) {
	handler := NewHealthHandler(sharedDB, nil)

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rr := httptest.NewRecorder()

	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusServiceUnavailable, rr.Code) // Still DOWN because rabbitConn is nil

	var response map[string]any
	err := json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)

	details := response["details"].(map[string]any)
	assert.Equal(t, "connected", details["database"])
}

func TestHealthHandler_ServeHTTP_UpThenDownWhenBrokerConnectionCloses(t *testing.T) {
	ctx := context.Background()
	rabbit, err := rabbitContainer.Run(ctx, "rabbitmq:3-management",
		testcontainers.WithWaitStrategy(wait.ForLog("Server startup complete").WithStartupTimeout(3*time.Minute)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rabbit.Terminate(ctx) })

	url, err := rabbit.AmqpURL(ctx)
	require.NoError(t, err)
	require.NoError(t, awaitBroker(url, brokerReadyTimeout), "rabbitmq container started but the broker is not ready")
	conn, err := amqp.Dial(url)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	handler := NewHealthHandler(sharedDB, conn)
	probe := func() (int, map[string]any) {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/health", nil))
		var body map[string]any
		require.NoError(t, json.NewDecoder(rr.Body).Decode(&body))
		return rr.Code, body
	}

	// Poll with a bounded deadline on each broker state instead of asserting once: under host
	// load the state is observed slightly late, and a single probe made the test flaky.
	awaitProbe := func(wantCode int, wantStatus, wantRabbit string) {
		t.Helper()
		// testify runs the condition in its own goroutine, which can outlive Eventually on timeout,
		// so the last observation is guarded for the failure report to be race-clean.
		var mu sync.Mutex
		var code int
		var body map[string]any
		ok := assert.Eventually(t, func() bool {
			c, b := probe()
			mu.Lock()
			code, body = c, b
			mu.Unlock()
			details, _ := b["details"].(map[string]any)
			return c == wantCode && b["status"] == wantStatus && details["rabbitmq"] == wantRabbit
		}, 30*time.Second, 100*time.Millisecond)
		if !ok {
			mu.Lock()
			defer mu.Unlock()
			t.Fatalf("health never reached %s/%s: last code=%d body=%v", wantStatus, wantRabbit, code, body)
		}
	}

	awaitProbe(http.StatusOK, "UP", "connected")

	require.NoError(t, conn.Close())
	awaitProbe(http.StatusServiceUnavailable, "DOWN", "disconnected")
}
