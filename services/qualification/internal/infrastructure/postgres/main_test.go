package postgres_test

import (
	"os"
	"testing"
)

// TestMain stops the Postgres container the tests share (see startPGAt).
func TestMain(m *testing.M) {
	code := m.Run()
	terminateSharedPG()
	os.Exit(code)
}
