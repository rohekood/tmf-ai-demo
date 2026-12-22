package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDialDB_AppliesPoolSettingsFromEnv(t *testing.T) {
	url := newDatabase(t)

	t.Setenv("DB_MAX_OPEN_CONNS", "7")
	t.Setenv("DB_MAX_IDLE_CONNS", "3")
	db, err := dialDB(url)
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	assert.Equal(t, 7, sqlDB.Stats().MaxOpenConnections)
}

func TestDialDB_DefaultPoolLimits(t *testing.T) {
	db, err := dialDB(newDatabase(t))
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqlDB.Close() })
	assert.Equal(t, 10, sqlDB.Stats().MaxOpenConnections)
}

func TestDialDB_Error(t *testing.T) {
	_, err := dialDB("postgres://nobody:nothing@127.0.0.1:1/none?sslmode=disable")
	assert.Error(t, err)
}
