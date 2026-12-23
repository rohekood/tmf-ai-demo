// Package porttest is the test support shared by the services' tests that start a server on a
// kernel-assigned port. It is for tests only: pkg/rabbitmq/import_guard_test.go fails the build
// of any non-test file that imports it. It depends on the standard library alone.
//
// Configuration never admits HTTP_PORT=0 (the kernel would pick a port nothing can probe), so a
// test asks for a kernel-assigned port with the valid Sentinel value, rewrites the bind address
// with Rewrite inside the service's listen seam, and learns the port the kernel chose with Bound.
package porttest

import (
	"net"
	"time"
)

// Sentinel is the HTTP_PORT value tests use to ask for a kernel-assigned port. It is a valid
// port; Rewrite turns the address that carries it into port 0 at the bind.
const Sentinel = "65535"

// Rewrite returns ":0" for the address ":"+Sentinel and addr unchanged otherwise.
func Rewrite(addr string) string {
	if addr == ":"+Sentinel {
		return ":0"
	}
	return addr
}

// failer is the part of testing.TB that Bound.Wait needs; a fake stands in for it in the
// package's own tests, and *testing.T satisfies it.
type failer interface {
	Helper()
	Fatal(args ...any)
}

// Bound collects the ports a service's one bind was assigned. The kernel assigns the port at
// that single bind, so no window exists between choosing a port and binding it for another
// process to take it (the former helpers listened on :0, closed and handed the number over,
// which could fail with "address already in use").
type Bound struct {
	ports   chan string
	timeout time.Duration
}

// NewBound returns an empty collector that Wait gives up on after 60 seconds.
func NewBound() *Bound {
	return &Bound{ports: make(chan string, 4), timeout: 60 * time.Second}
}

// Record notes the address a listener bound ("host:port") and returns its port. Call it from the
// listen seam after a successful bind. It never blocks: the collector holds the four most recent
// ports, and a fifth bind without a Wait in between discards the oldest one.
func (b *Bound) Record(addr string) string {
	_, port, _ := net.SplitHostPort(addr)
	for {
		select {
		case b.ports <- port:
			return port
		default:
			select {
			case <-b.ports:
			default:
			}
		}
	}
}

// Wait returns the next recorded port, failing t when none arrives in time.
func (b *Bound) Wait(t failer, what string) string {
	t.Helper()
	select {
	case p := <-b.ports:
		return p
	case <-time.After(b.timeout):
		t.Fatal("the " + what + " never bound a port")
		return ""
	}
}
