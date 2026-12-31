package partyid

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCanonical(t *testing.T) {
	const lower = "0a1b2c3d-0000-4000-8000-abcdef012345"
	for in, want := range map[string]string{
		"0A1B2C3D-0000-4000-8000-ABCDEF012345":    lower,
		" {0A1B2C3D-0000-4000-8000-ABCDEF012345}": lower,
		"urn:uuid:" + lower:                       lower,
		"\u00a0" + lower + "\u3000":               lower,
		"  Customer-ABC ":                         "Customer-ABC",
		"":                                        "",
	} {
		assert.Equal(t, want, Canonical(in), "%q", in)
	}
}
