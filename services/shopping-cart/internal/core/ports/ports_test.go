package ports_test

import (
	"testing"

	"tmf/services/shopping-cart/internal/core/ports"

	"github.com/stretchr/testify/assert"
)

func TestConfigurationInvalidError(t *testing.T) {
	e := &ports.ConfigurationInvalidError{Violations: []ports.ConfigurationViolation{{Code: "A", Message: "One."}, {Code: "B", Message: "Two."}}}
	assert.Equal(t, "One. Two.", e.Messages())
	assert.Contains(t, e.Error(), "One. Two.")
	assert.ErrorIs(t, e, ports.ErrConfigurationInvalid)
	assert.NotErrorIs(t, e, ports.ErrConfiguratorUnavailable)
}
