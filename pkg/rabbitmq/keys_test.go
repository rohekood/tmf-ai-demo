package rabbitmq

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestKey_StringRoundTrip(t *testing.T) {
	assert.Equal(t, "Authorization", Key(HeaderAuthorization).String())
	assert.Equal(t, "correlation_id", ContextKeyCorrelationID.String())
}
