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
