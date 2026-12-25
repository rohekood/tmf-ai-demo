package domain

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseSagaAmountAdmitsZeroAndParsesDecimals(t *testing.T) {
	for in, want := range map[string]int64{"0": 0, "0.0": 0, "0.00": 0, " 12.5 ": 1250, "29.99": 2999, "1000": 100000} {
		got, err := ParseSagaAmount(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
}

func TestParseSagaAmountRefusesWhatIsNotMoney(t *testing.T) {
	for _, in := range []string{"", "null", "-1", "-0", "1e3", "12.345", "0.001", "abc", `"12"`, "1000000000"} {
		_, err := ParseSagaAmount(in)
		require.Error(t, err, in)
		assert.True(t, errors.Is(err, ErrInvalid), in)
	}
}

func TestCleanSagaID(t *testing.T) {
	got, err := CleanSagaID("  6f1c0e1e-8f0e-4a43-b9c4-6a7b8c9d0e1f ")
	require.NoError(t, err)
	assert.Equal(t, "6f1c0e1e-8f0e-4a43-b9c4-6a7b8c9d0e1f", got)
	for _, in := range []string{"", "   ", strings.Repeat("s", 256), "has space", "naïve"} {
		_, err := CleanSagaID(in)
		require.Error(t, err, in)
		assert.True(t, errors.Is(err, ErrInvalid), in)
	}
}
