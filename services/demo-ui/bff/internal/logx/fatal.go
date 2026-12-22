// Package logx holds the small logging helpers shared by the BFF binaries.
package logx

import (
	"fmt"
	"io"
	"log/slog"
	"os"
)

// exit terminates the process; a variable so tests can observe it.
var exit = os.Exit

// Fatalf logs an unrecoverable error through the default slog logger and exits
// with status 1. It replaces log.Fatalf; the output format is whatever the
// default slog handler is configured to produce.
func Fatalf(format string, args ...any) {
	slog.Error(fmt.Sprintf(format, args...))
	exit(1)
}

// Init installs a JSON slog handler writing to w as the process default logger, the structured
// format docs/architecture/GENERAL_STANDARDS.md s.4 requires (the other services do the same in
// their main). Every BFF binary calls it first so that all logs, including Fatalf, are JSON.
func Init(w io.Writer) {
	slog.SetDefault(slog.New(slog.NewJSONHandler(w, nil)))
}
