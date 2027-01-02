package http_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"tmf/services/party-management/internal/infrastructure/rabbitmq"
	apihttp "tmf/services/party-management/internal/transport/http"

	"context"

	"database/sql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	pgContainer "github.com/testcontainers/testcontainers-go/modules/postgres"
	rmqContainer "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestHealthHandler(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Skipf("Skipping integration test: testcontainers unavailable (%v)", r)
		}
	}()
	ctx := context.Background()
	pg, err := pgContainer.Run(ctx, "postgres:15",
		pgContainer.WithDatabase("testdb"),
		pgContainer.WithUsername("postgres"),
		pgContainer.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(30*time.Second)),
	)
	if err != nil {
		t.Skipf("Skipping test due to testcontainers error: %s", err)
		return
	}
	defer func() { _ = pg.Terminate(ctx) }()

	pgConnStr, err := pg.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)

	db, err := gorm.Open(gormPostgres.Open(pgConnStr), &gorm.Config{})
	require.NoError(t, err)

	rmq := rabbitmq.NewConnectionManager("amqp://guest:guest@localhost:1234/")

	handler := apihttp.NewHealthHandler(db, rmq)

	req, _ := http.NewRequest("GET", "/health", nil)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusServiceUnavailable, rr.Code)

	var resp map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &resp)

	assert.Equal(t, "DOWN", resp["status"])
	details := resp["details"].(map[string]any)
	assert.Equal(t, "OK", details["db"])
	assert.Equal(t, "connection closed", details["rabbitmq"])
}

func TestHealthHandler_DBDown(t *testing.T) {
	db, _ := gorm.Open(gormPostgres.Open("postgres://postgres:wrong@localhost:5432/testdb"), &gorm.Config{})
	rmq := rabbitmq.NewConnectionManager("amqp://guest:guest@localhost:1234/")
	handler := apihttp.NewHealthHandler(db, rmq)

	req, _ := http.NewRequest("GET", "/health", nil)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusServiceUnavailable, rr.Code)
}

func TestMetricsHandler(t *testing.T) {
	handler := apihttp.MetricsHandler()
	req, _ := http.NewRequest("GET", "/metrics", nil)
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
}

// notSQLPool is a gorm connection pool that is not backed by database/sql, so
// gorm.DB.DB() reports ErrInvalidDB.
type notSQLPool struct{}

func (notSQLPool) PrepareContext(context.Context, string) (*sql.Stmt, error) { return nil, nil }
func (notSQLPool) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, nil
}
func (notSQLPool) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, nil
}
func (notSQLPool) QueryRowContext(context.Context, string, ...any) *sql.Row { return nil }

func TestHealthHandler_NoSQLDB(t *testing.T) {
	db := &gorm.DB{Config: &gorm.Config{ConnPool: notSQLPool{}}}
	rmq := rabbitmq.NewConnectionManager("amqp://guest:guest@localhost:1234/")
	handler := apihttp.NewHealthHandler(db, rmq)

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, httptest.NewRequest("GET", "/health", nil))

	assert.Equal(t, http.StatusServiceUnavailable, rr.Code)
	var resp map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.Equal(t, "failed to get sql.DB", resp["details"].(map[string]any)["db"])
}

func TestHealthHandler_AllUp(t *testing.T) {
	defer func() {
		if r := recover(); r != nil {
			t.Skipf("Skipping integration test: testcontainers unavailable (%v)", r)
		}
	}()
	ctx := context.Background()

	pg, err := pgContainer.Run(ctx, "postgres:15",
		pgContainer.WithDatabase("testdb"),
		pgContainer.WithUsername("postgres"),
		pgContainer.WithPassword("postgres"),
		testcontainers.WithWaitStrategy(wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(30*time.Second)),
	)
	if pg != nil {
		t.Cleanup(func() { _ = pg.Terminate(ctx) })
	}
	if err != nil {
		t.Skipf("Skipping test due to testcontainers error: %s", err)
	}
	rmqC, err := rmqContainer.Run(ctx, "rabbitmq:3-management")
	if rmqC != nil {
		t.Cleanup(func() { _ = rmqC.Terminate(ctx) })
	}
	if err != nil {
		t.Skipf("Skipping test due to testcontainers error: %s", err)
	}

	pgConnStr, err := pg.ConnectionString(ctx, "sslmode=disable")
	require.NoError(t, err)
	db, err := gorm.Open(gormPostgres.Open(pgConnStr), &gorm.Config{})
	require.NoError(t, err)
	amqpURL, err := rmqC.AmqpURL(ctx)
	require.NoError(t, err)
	require.NoError(t, awaitBroker(amqpURL, brokerReadyTimeout), "rabbitmq container started but the broker is not ready")
	rmq := rabbitmq.NewConnectionManager(amqpURL)
	require.NoError(t, rmq.Connect())
	t.Cleanup(func() { _ = rmq.Close() })

	rr := httptest.NewRecorder()
	apihttp.NewHealthHandler(db, rmq).ServeHTTP(rr, httptest.NewRequest("GET", "/health", nil))

	assert.Equal(t, http.StatusOK, rr.Code)
	var resp map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.Equal(t, "UP", resp["status"])
	details := resp["details"].(map[string]any)
	assert.Equal(t, "OK", details["db"])
	assert.Equal(t, "OK", details["rabbitmq"])
}

// A failed DB ping must not leak the driver's error text (host, port, user) into the
// health response; the status code (what k8s probes read) stays 503.
func TestHealthHandler_DBPingErrorIsNotLeaked(t *testing.T) {
	// gorm.Open pings and returns the error alongside a usable *gorm.DB.
	db, _ := gorm.Open(gormPostgres.Open("postgres://leakuser:leakpass@127.0.0.1:1/leakdb?sslmode=disable&connect_timeout=1"), &gorm.Config{})
	require.NotNil(t, db)
	rmq := rabbitmq.NewConnectionManager("amqp://guest:guest@localhost:1234/")

	rr := httptest.NewRecorder()
	apihttp.NewHealthHandler(db, rmq).ServeHTTP(rr, httptest.NewRequest("GET", "/health", nil))

	assert.Equal(t, http.StatusServiceUnavailable, rr.Code)
	var resp map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	assert.Equal(t, "DOWN", resp["status"])
	assert.Equal(t, "database unreachable", resp["details"].(map[string]any)["db"])
	for _, secret := range []string{"leakuser", "leakpass", "leakdb", "127.0.0.1", "refused"} {
		assert.NotContains(t, rr.Body.String(), secret)
	}
}
