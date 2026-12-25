package ports_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports"
)

func TestValidationResult(t *testing.T) {
	missing := []domain.Failure{{Field: "number"}}
	failed := []domain.Failure{{Field: "city"}}
	assert.Equal(t, domain.ResultSuccess, ports.Validation{}.Result())
	assert.Equal(t, domain.ResultPartial, ports.Validation{Missing: missing}.Result())
	assert.Equal(t, domain.ResultFail, ports.Validation{Failures: failed}.Result())
	assert.Equal(t, domain.ResultFail, ports.Validation{Failures: failed, Missing: missing}.Result(), "a failure wins")
}
