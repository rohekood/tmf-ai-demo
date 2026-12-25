//go:build !linux

package main

import "testing"

// captureStdout cannot redirect file descriptor 1 portably (it needs dup3), so tests that
// depend on it are skipped off Linux. The file exists so the package's tests still compile.
func captureStdout(t *testing.T, _ func()) string {
	t.Helper()
	t.Skip("stdout capture via dup3 is only supported on linux")
	return ""
}
