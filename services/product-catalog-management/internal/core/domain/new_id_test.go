package domain

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewID(t *testing.T) {
	assert.Equal(t, "given-id", NewID("given-id"))
	generated := NewID("")
	_, err := uuid.Parse(generated)
	require.NoError(t, err)
	assert.NotEqual(t, generated, NewID(""))
}
