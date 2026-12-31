package nms_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeNMS is an in-memory network management system with the wire protocol of nms.HTTP. It refuses
// an apply whose vlanId is "invalid" (422), fails the test of a configuration whose signal is "bad",
// holds one configuration per external id, and counts what it was asked.
type fakeNMS struct {
	*httptest.Server
	mu      sync.Mutex
	configs map[string]map[string]string // ref -> parameters
	calls   int
	auth    []string
}

func newFakeNMS(t *testing.T) *fakeNMS {
	t.Helper()
	f := &fakeNMS{configs: map[string]map[string]string{}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

// held is the number of configurations the network holds.
func (f *fakeNMS) held() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.configs)
}

func (f *fakeNMS) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	path := strings.TrimPrefix(r.URL.Path, "/v1/configurations/")
	switch {
	case r.Method == http.MethodPut:
		var b struct {
			Profile    string            `json:"profile"`
			Parameters map[string]string `json:"parameters"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		if b.Parameters["vlanId"] == "invalid" {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"detail":"vlan 4095 is not available"}`))
			return
		}
		ref := "cfg-" + path
		if _, ok := f.configs[ref]; !ok {
			f.configs[ref] = b.Parameters
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"ref":"` + ref + `"}`))
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/tests"):
		params, ok := f.configs[strings.TrimSuffix(path, "/tests")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if params["signal"] == "bad" {
			_, _ = w.Write([]byte(`{"passed":false,"detail":"no sync on the line"}`))
			return
		}
		_, _ = w.Write([]byte(`{"passed":true,"detail":"line in sync"}`))
	case r.Method == http.MethodDelete:
		if _, ok := f.configs[path]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		delete(f.configs, path)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}
