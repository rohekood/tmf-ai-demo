// Package logx holds the small logging helpers shared by the BFF binaries.
package logx

import (
	"fmt"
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
