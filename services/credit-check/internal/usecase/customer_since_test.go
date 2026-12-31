package usecase_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/usecase"
)

type fakeSinceStore struct {
	id    string
	since time.Time
	calls int
	err   error
}

func (f *fakeSinceStore) RecordCustomerSince(_ context.Context, id string, since time.Time) error {
	f.calls++
	f.id, f.since = id, since
	return f.err
}

func TestRecordCustomerSinceStoresTheDate(t *testing.T) {
	store := &fakeSinceStore{}
	since := time.Date(2023, 1, 2, 0, 0, 0, 0, time.UTC)

	require.NoError(t, usecase.NewRecordCustomerSince(store).RecordCustomerSince(context.Background(), "c-1", since))

	assert.Equal(t, "c-1", store.id)
	assert.Equal(t, since, store.since)
}

func TestRecordCustomerSinceRejectsAnEventWithoutIDOrDate(t *testing.T) {
	store := &fakeSinceStore{}
	uc := usecase.NewRecordCustomerSince(store)
	err := uc.RecordCustomerSince(context.Background(), " ", time.Now())
	require.ErrorIs(t, err, domain.ErrInvalidCustomerEvent)
	err = uc.RecordCustomerSince(context.Background(), "c-1", time.Time{})
	require.ErrorIs(t, err, domain.ErrInvalidCustomerEvent)
	assert.Zero(t, store.calls)
}

func TestRecordCustomerSinceReturnsAStoreFailure(t *testing.T) {
	boom := errors.New("db down")
	err := usecase.NewRecordCustomerSince(&fakeSinceStore{err: boom}).RecordCustomerSince(context.Background(), "c-1", time.Now())
	require.ErrorIs(t, err, boom)
	assert.NotErrorIs(t, err, domain.ErrInvalidCustomerEvent)
}

func TestRecordCustomerSinceStoresTheCanonicalCustomerID(t *testing.T) {
	store := &fakeSinceStore{}
	require.NoError(t, usecase.NewRecordCustomerSince(store).RecordCustomerSince(context.Background(), " 0A1B2C3D-0000-4000-8000-ABCDEF012345 ", time.Now()))
	assert.Equal(t, "0a1b2c3d-0000-4000-8000-abcdef012345", store.id)
}
