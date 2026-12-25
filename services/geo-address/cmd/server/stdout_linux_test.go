package main

import (
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// captureStdout returns what fn writes to the process's standard output. It redirects file
// descriptor 1, not os.Stdout, because GORM's default logger holds the original *os.File.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdout")
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	saved, err := syscall.Dup(1)
	require.NoError(t, err)
	require.NoError(t, syscall.Dup3(int(f.Fd()), 1, 0))
	func() {
		defer func() {
			require.NoError(t, syscall.Dup3(saved, 1, 0))
			require.NoError(t, syscall.Close(saved))
		}()
		fn()
	}()
	out, err := os.ReadFile(f.Name())
	require.NoError(t, err)
	return string(out)
}
