package ports_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports"
)

func TestValidationIsValidWithoutFailures(t *testing.T) {
	assert.True(t, ports.Validation{}.Valid())
	assert.False(t, ports.Validation{Failures: []domain.Failure{{Field: "city"}}}.Valid())
}
