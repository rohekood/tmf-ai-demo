package porttest

import (
	"strings"
	"testing"
	"time"
)

func TestRewriteMapsOnlyTheSentinelAddress(t *testing.T) {
	if got := Rewrite(":" + Sentinel); got != ":0" {
		t.Fatalf("sentinel: got %q", got)
	}
	for _, addr := range []string{":8080", ":0", "127.0.0.1:" + Sentinel, ""} {
		if got := Rewrite(addr); got != addr {
			t.Fatalf("Rewrite(%q) = %q, want it unchanged", addr, got)
		}
	}
}

func TestBoundReturnsRecordedPortsInOrder(t *testing.T) {
	b := NewBound()
	if got := b.Record("127.0.0.1:4001"); got != "4001" {
		t.Fatalf("Record returned %q", got)
	}
	b.Record("[::]:4002")
	for _, want := range []string{"4001", "4002"} {
		if got := b.Wait(t, "server"); got != want {
			t.Fatalf("Wait = %q, want %q", got, want)
		}
	}
}

type fakeT struct{ msg string }

func (*fakeT) Helper()          {}
func (f *fakeT) Fatal(a ...any) { f.msg = a[0].(string) }

func TestBoundWaitFailsWhenNothingBinds(t *testing.T) {
	b := NewBound()
	b.timeout = 10 * time.Millisecond
	f := &fakeT{}
	if got := b.Wait(f, "probe server"); got != "" {
		t.Fatalf("Wait = %q, want empty", got)
	}
	if !strings.Contains(f.msg, "the probe server never bound a port") {
		t.Fatalf("Fatal message = %q", f.msg)
	}
}
