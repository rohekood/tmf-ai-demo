// Package envconfig holds small helpers for reading service configuration from the environment.
package envconfig

import (
	"fmt"
	"strconv"
	"time"
)

// PositiveDuration reads the Go duration held in the environment variable name (value is its
// content); unset or empty is def, anything that is not a positive duration is an error that
// names the variable and quotes the example (for instance "168h").
func PositiveDuration(name, value string, def time.Duration, example string) (time.Duration, error) {
	if value == "" {
		return def, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid %s %q: want a positive duration such as %s", name, value, example)
	}
	return d, nil
}

// NonNegativeDuration is PositiveDuration but also accepts zero (for a setting where zero means
// unlimited or disabled); unset or empty is def, a negative or unparsable value is an error.
func NonNegativeDuration(name, value string, def time.Duration, example string) (time.Duration, error) {
	if value == "" {
		return def, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid %s %q: want a non-negative duration such as %s", name, value, example)
	}
	return d, nil
}

// IntAtLeast reads the base-10 integer held in the environment variable name (value is its
// content); unset or empty is def, anything that is not an integer of at least min is an error
// that names the variable and the bound.
func IntAtLeast(name, value string, def, min int) (int, error) {
	if value == "" {
		return def, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < min {
		return 0, fmt.Errorf("invalid %s %q: want an integer of at least %d", name, value, min)
	}
	return n, nil
}
