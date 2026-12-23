package rabbitmq

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeriveCreateID(t *testing.T) {
	a := DeriveCreateID("catalog.offering", "corr-1")
	_, err := uuid.Parse(a)
	require.NoError(t, err)

	again := DeriveCreateID("catalog.offering", "corr-1")
	assert.Equal(t, a, again, "same message maps to the same id")

	other := DeriveCreateID("catalog.offering", "corr-2")
	assert.NotEqual(t, a, other, "another message gets another id")

	otherScope := DeriveCreateID("catalog.category", "corr-1")
	assert.NotEqual(t, a, otherScope, "another entity kind gets another id")
}

func TestDeriveCreateID_NoCorrelationIDIsRandom(t *testing.T) {
	a := DeriveCreateID("catalog.offering", "")
	b := DeriveCreateID("catalog.offering", "")
	_, err := uuid.Parse(a)
	require.NoError(t, err)
	assert.NotEqual(t, a, b)
}
