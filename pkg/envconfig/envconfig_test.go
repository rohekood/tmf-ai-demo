package envconfig_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/envconfig"
)

func TestPositiveDuration(t *testing.T) {
	d, err := envconfig.PositiveDuration("X", "", 5*time.Hour, "1h")
	require.NoError(t, err)
	assert.Equal(t, 5*time.Hour, d, "unset is the default")

	d, err = envconfig.PositiveDuration("X", "90m", 5*time.Hour, "1h")
	require.NoError(t, err)
	assert.Equal(t, 90*time.Minute, d)

	for _, v := range []string{"x", "0", "-1s"} {
		_, err = envconfig.PositiveDuration("X", v, time.Hour, "168h")
		assert.EqualError(t, err, `invalid X "`+v+`": want a positive duration such as 168h`)
	}
}

func TestNonNegativeDuration(t *testing.T) {
	d, err := envconfig.NonNegativeDuration("X", "", 5*time.Hour, "1h")
	require.NoError(t, err)
	assert.Equal(t, 5*time.Hour, d, "unset is the default")

	for v, want := range map[string]time.Duration{"0": 0, "0s": 0, "90m": 90 * time.Minute} {
		d, err = envconfig.NonNegativeDuration("X", v, time.Hour, "1h")
		require.NoError(t, err)
		assert.Equal(t, want, d)
	}

	for _, v := range []string{"x", "-1s"} {
		_, err = envconfig.NonNegativeDuration("X", v, time.Hour, "30m")
		assert.EqualError(t, err, `invalid X "`+v+`": want a non-negative duration such as 30m`)
	}
}

func TestIntAtLeast(t *testing.T) {
	n, err := envconfig.IntAtLeast("X", "", 3, 1)
	require.NoError(t, err)
	assert.Equal(t, 3, n, "unset is the default")

	n, err = envconfig.IntAtLeast("X", "7", 3, 1)
	require.NoError(t, err)
	assert.Equal(t, 7, n)

	n, err = envconfig.IntAtLeast("X", "1", 3, 1)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the bound itself is valid")

	for _, v := range []string{"x", "1.5", "0", "-2"} {
		_, err = envconfig.IntAtLeast("X", v, 3, 1)
		assert.EqualError(t, err, `invalid X "`+v+`": want an integer of at least 1`)
	}
}
