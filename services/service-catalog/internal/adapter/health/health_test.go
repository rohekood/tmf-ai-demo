package health_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-catalog/internal/adapter/health"
)

func get(t *testing.T, ping func(context.Context) error, path string) (int, map[string]any) {
	t.Helper()
	mux := http.NewServeMux()
	health.New(ping).Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	return rec.Code, body
}

var (
	up   = func(context.Context) error { return nil }
	down = func(context.Context) error { return errors.New("db down") }
)

func TestLivenessIgnoresTheDatabase(t *testing.T) {
	code, body := get(t, down, "/healthz")
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, "UP", body["status"])
}

func TestReadinessFollowsTheDatabase(t *testing.T) {
	for _, path := range []string{"/readyz", "/health"} {
		code, body := get(t, up, path)
		assert.Equal(t, http.StatusOK, code, path)
		assert.Equal(t, "UP", body["status"])
		assert.Equal(t, map[string]any{"database": "connected"}, body["details"])

		code, body = get(t, down, path)
		assert.Equal(t, http.StatusServiceUnavailable, code, path)
		assert.Equal(t, "DOWN", body["status"])
		assert.Equal(t, map[string]any{"database": "unreachable"}, body["details"])
	}
}

func TestReadinessBoundsTheDatabasePing(t *testing.T) {
	hung := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	code, _ := get(t, hung, "/readyz")
	assert.Equal(t, http.StatusServiceUnavailable, code, "a hung database fails readiness instead of hanging the probe")
}

type failingWriter struct{ header http.Header }

func (f *failingWriter) Header() http.Header       { return f.header }
func (f *failingWriter) WriteHeader(int)           {}
func (f *failingWriter) Write([]byte) (int, error) { return 0, errors.New("closed") }

func TestAFailedWriteIsLoggedNotFatal(t *testing.T) {
	mux := http.NewServeMux()
	health.New(up).Register(mux)
	assert.NotPanics(t, func() {
		mux.ServeHTTP(&failingWriter{header: http.Header{}}, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	})
}
