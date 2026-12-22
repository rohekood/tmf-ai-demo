package testsupport_test

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/qualification/internal/testsupport"
)

func server(t *testing.T, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "guest" || pass != "guest" || r.URL.Path != "/api/connections" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestConnectionNames_ListsNamedConnectionsOnly(t *testing.T) {
	base := server(t, `[{"client_properties":{"connection_name":"a"}},{"client_properties":{}},{"client_properties":{"connection_name":7}},{"client_properties":{"connection_name":"b"}}]`)
	names, err := testsupport.ConnectionNames(base)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, names)
}

func TestConnectionNames_Errors(t *testing.T) {
	_, err := testsupport.ConnectionNames("http://127.0.0.1:1")
	assert.Error(t, err, "unreachable")
	_, err = testsupport.ConnectionNames("http://bad host")
	assert.Error(t, err, "bad URL")
	_, err = testsupport.ConnectionNames(server(t, "not json"))
	assert.Error(t, err, "bad body")
}

func TestAwaitConnectionName_FoundAfterAPoll(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) < 3 {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_, _ = w.Write([]byte(`[{"client_properties":{"connection_name":"want"}}]`))
	}))
	defer srv.Close()
	require.NoError(t, testsupport.AwaitConnectionName(srv.URL, "want", 10*time.Second, time.Millisecond))
	assert.EqualValues(t, 3, calls.Load())
}

func TestAwaitConnectionName_TimesOutNamingWhatItSaw(t *testing.T) {
	base := server(t, `[{"client_properties":{"connection_name":"other"}}]`)
	err := testsupport.AwaitConnectionName(base, "want", 20*time.Millisecond, time.Millisecond)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"want"`)
	assert.Contains(t, err.Error(), "other")
}

func TestAwaitConnectionName_APIErrorIsReturned(t *testing.T) {
	assert.Error(t, testsupport.AwaitConnectionName("http://127.0.0.1:1", "want", time.Second, time.Millisecond))
}
