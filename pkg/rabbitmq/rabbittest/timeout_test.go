package rabbittest

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A management API that accepts the request and never answers must fail the call within the
// request timeout, not hang it until the go test timeout.
func TestConnectionNames_HungAPIFailsWithinTheTimeout(t *testing.T) {
	old := requestTimeout
	requestTimeout = 50 * time.Millisecond
	t.Cleanup(func() { requestTimeout = old })
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })

	done := make(chan error, 1)
	go func() {
		_, err := ConnectionNames(srv.URL)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("want a timeout error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ConnectionNames did not return: the request has no timeout")
	}
}
