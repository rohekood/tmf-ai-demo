package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenDB_AppliesPoolSettingsFromEnv(t *testing.T) {
	t.Setenv("DB_MAX_OPEN_CONNS", "7")
	db, err := openDB(pgURL)
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	assert.Equal(t, 7, sqlDB.Stats().MaxOpenConnections)
}

func TestOpenDB_DefaultPoolLimits(t *testing.T) {
	db, err := openDB(pgURL)
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	assert.Equal(t, 10, sqlDB.Stats().MaxOpenConnections)
}

func TestOpenDB_Error(t *testing.T) {
	_, err := openDB("postgres://nobody:nothing@127.0.0.1:1/none?sslmode=disable")
	assert.Error(t, err)
}
