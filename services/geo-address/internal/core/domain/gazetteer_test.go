package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/services/geo-address/internal/core/domain"
)

func TestHouseNumber(t *testing.T) {
	for in, want := range map[string]struct {
		n  int
		ok bool
	}{
		"12": {12, true}, "12a": {12, true}, "12-14": {12, true}, "007": {7, true},
		"999999999": {999999999, true},
		"":          {0, false}, "A": {0, false}, "Haus 3": {0, false}, " 3": {0, false},
		"1000000000": {0, false},
	} {
		n, ok := domain.HouseNumber(in)
		assert.Equal(t, want.ok, ok, in)
		assert.Equal(t, want.n, n, in)
	}
}
