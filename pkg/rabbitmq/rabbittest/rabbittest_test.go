package rabbittest_test

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tmf/pkg/rabbitmq/rabbittest"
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
	names, err := rabbittest.ConnectionNames(base)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names, []string{"a", "b"}) {
		t.Fatalf("got %v", names)
	}
}

func TestConnectionNames_Errors(t *testing.T) {
	if _, err := rabbittest.ConnectionNames("http://127.0.0.1:1"); err == nil {
		t.Error("unreachable: want an error")
	}
	if _, err := rabbittest.ConnectionNames("http://bad host"); err == nil {
		t.Error("bad URL: want an error")
	}
	if _, err := rabbittest.ConnectionNames(server(t, "not json")); err == nil {
		t.Error("bad body: want an error")
	}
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
	if err := rabbittest.AwaitConnectionName(srv.URL, "want", 10*time.Second, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3", calls.Load())
	}
}

func TestAwaitConnectionName_TimesOutNamingWhatItSaw(t *testing.T) {
	base := server(t, `[{"client_properties":{"connection_name":"other"}}]`)
	err := rabbittest.AwaitConnectionName(base, "want", 20*time.Millisecond, time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), `"want"`) || !strings.Contains(err.Error(), "other") {
		t.Fatalf("got %v, want an error naming want and other", err)
	}
}

func TestAwaitConnectionName_APIErrorIsReturned(t *testing.T) {
	if err := rabbittest.AwaitConnectionName("http://127.0.0.1:1", "want", time.Second, time.Millisecond); err == nil {
		t.Fatal("want an error")
	}
}
