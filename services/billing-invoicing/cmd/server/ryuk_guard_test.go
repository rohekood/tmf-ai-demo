package main

import (
	"fmt"
	"strconv"
	"testing"
)

// requireRyukEnabled enforces the requirement documented on startContainer: Ryuk, testcontainers'
// reaper, is the only backstop for a container whose id is unknown because the start deadline fired
// inside the Docker create call, so it must not be disabled for this package's tests. It accepts
// the variable's value as testcontainers-go does (a boolean); an unset or empty value means enabled.
func requireRyukEnabled(value string) error {
	if value == "" {
		return nil
	}
	disabled, err := strconv.ParseBool(value)
	if err != nil {
		return fmt.Errorf("TESTCONTAINERS_RYUK_DISABLED=%q is not a boolean: unset it", value)
	}
	if disabled {
		return fmt.Errorf("TESTCONTAINERS_RYUK_DISABLED=%q: these tests need Ryuk enabled, because it is the "+
			"only cleanup for a container whose start timed out inside the Docker create call (its id is "+
			"unknown, so startContainer cannot terminate it); unset the variable or set it to false", value)
	}
	return nil
}

func TestRequireRyukEnabled(t *testing.T) {
	for _, ok := range []string{"", "false", "0", "FALSE"} {
		if err := requireRyukEnabled(ok); err != nil {
			t.Errorf("value %q: unexpected error %v", ok, err)
		}
	}
	for _, bad := range []string{"true", "1", "T", "yes"} {
		if err := requireRyukEnabled(bad); err == nil {
			t.Errorf("value %q: expected an error", bad)
		}
	}
}
