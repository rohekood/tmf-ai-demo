// Package httpport is the one definition of how the services read HTTP_PORT: an empty value
// means the service's default, and anything else must be an integer from 1 to 65535. 0 is never
// accepted (the kernel would pick a port nothing can probe) and a non-numeric value would
// otherwise only fail at bind time. It depends on the standard library alone.
package httpport

import (
	"fmt"
	"strconv"
)

// Min and Max bound a valid port.
const (
	Min = 1
	Max = 65535
)

// Resolve returns value, or def when value is empty (a chart that templates an empty value means
// "use the default"), and checks the result with Validate. def is checked as well, so a service
// cannot ship an invalid default.
func Resolve(value, def string) (string, error) {
	if value == "" {
		value = def
	}
	return value, Validate(value)
}

// Validate reports an error unless port is an integer from Min to Max. The text names the
// variable and quotes the value, and is the same in every service.
func Validate(port string) error {
	if n, err := strconv.Atoi(port); err != nil || n < Min || n > Max {
		return fmt.Errorf("invalid HTTP_PORT %q: must be an integer from %d to %d", port, Min, Max)
	}
	return nil
}
