package logx

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestFatalfLogsErrorAndExits1(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	prevExit := exit
	code := -1
	exit = func(c int) { code = c }
	t.Cleanup(func() { slog.SetDefault(prev); exit = prevExit })

	Fatalf("boom %d", 7)

	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	out := buf.String()
	for _, want := range []string{`"level":"ERROR"`, `"msg":"boom 7"`} {
		if !strings.Contains(out, want) {
			t.Errorf("log %q missing %s", out, want)
		}
	}
}
