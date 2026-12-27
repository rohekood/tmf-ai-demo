package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestRun_ServesUntilCancelled(t *testing.T) {
	// Pick a free port first so the test can reach the server.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	port := "39517"
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envOf(map[string]string{"ISSUER_URL": "http://localhost:" + port + "/", "PORT": port}))
	}()
	var resp *http.Response
	var err error
	for range 50 {
		if resp, err = http.Get("http://127.0.0.1:" + port + "/.well-known/openid-configuration"); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("discovery = %d", resp.StatusCode)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run = %v", err)
	}
}

func TestRun_Errors(t *testing.T) {
	if err := run(context.Background(), envOf(nil)); err == nil || !strings.Contains(err.Error(), "required") {
		t.Errorf("missing ISSUER_URL: %v", err)
	}
	if err := run(context.Background(), envOf(map[string]string{"ISSUER_URL": "http://x/", "PORT": "-1"})); err == nil || !strings.Contains(err.Error(), "listen") {
		t.Errorf("bad port: %v", err)
	}
}

func TestMain_Runs(t *testing.T) {
	old := fatalf
	t.Cleanup(func() { fatalf = old })

	prevLog := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prevLog) })
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))

	var got string
	fatalf = func(f string, a ...any) { got = fmt.Sprintf(f, a...) }
	t.Setenv("ISSUER_URL", "")
	main()
	// GENERAL_STANDARDS s.4: main installs a JSON default logger.
	if _, ok := slog.Default().Handler().(*slog.JSONHandler); !ok {
		t.Errorf("default slog handler = %T, want *slog.JSONHandler", slog.Default().Handler())
	}
	if !strings.Contains(got, "devissuer") {
		t.Errorf("fatalf = %q", got)
	}

	// Success path: serve, then stop through SIGINT.
	got = ""
	t.Setenv("ISSUER_URL", "http://localhost:0/")
	t.Setenv("PORT", "0")
	done := make(chan struct{})
	go func() { main(); close(done) }()
	time.Sleep(300 * time.Millisecond)
	p, _ := os.FindProcess(os.Getpid())
	_ = p.Signal(os.Interrupt)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("main did not stop")
	}
	if got != "" {
		t.Errorf("unexpected fatalf %q", got)
	}
}

func TestSplitList(t *testing.T) {
	got := splitList(" http://a , ,http://b")
	if len(got) != 2 || got[0] != "http://a" || got[1] != "http://b" {
		t.Errorf("splitList = %v", got)
	}
	if splitList("") != nil {
		t.Error("empty must give nil")
	}
}
