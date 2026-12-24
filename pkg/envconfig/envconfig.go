// Package envconfig holds small helpers for reading service configuration from the environment.
package envconfig

import (
	"fmt"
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
