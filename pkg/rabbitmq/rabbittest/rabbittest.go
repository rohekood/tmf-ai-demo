// Package rabbittest holds helpers shared by the services' tests that run against a real
// RabbitMQ broker. It is imported only from _test.go files.
package rabbittest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"time"
)

// requestTimeout bounds one management API request, so a hung broker fails the calling test
// instead of stalling it until the go test timeout.
var requestTimeout = 10 * time.Second

// ConnectionNames lists the connection_name client property of every connection on the broker,
// through its management API at base (for example http://host:15672, guest/guest).
func ConnectionNames(base string) ([]string, error) {
	req, err := http.NewRequest(http.MethodGet, base+"/api/connections", nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth("guest", "guest")
	resp, err := (&http.Client{Timeout: requestTimeout}).Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var conns []struct {
		Props map[string]any `json:"client_properties"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&conns); err != nil {
		return nil, err
	}
	var names []string
	for _, c := range conns {
		if n, ok := c.Props["connection_name"].(string); ok {
			names = append(names, n)
		}
	}
	return names, nil
}

// AwaitConnectionName polls the management API at base every poll until a connection named
// want is listed (the API reports connections with a delay), or returns an error after timeout
// that includes the names last seen.
func AwaitConnectionName(base, want string, timeout, poll time.Duration) error {
	var names []string
	for deadline := time.Now().Add(timeout); ; time.Sleep(poll) {
		var err error
		if names, err = ConnectionNames(base); err != nil {
			return err
		}
		if slices.Contains(names, want) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("connection name %q not listed on the broker (got %v)", want, names)
		}
	}
}
