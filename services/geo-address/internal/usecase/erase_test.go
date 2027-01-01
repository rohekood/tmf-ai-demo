package usecase_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/usecase"
)

type stubEraser struct {
	got domain.Erased
	err error
	id  string
}

func (s *stubEraser) Erase(_ context.Context, id string) (domain.Erased, error) {
	s.id = id
	return s.got, s.err
}

func TestEraseAddressLogsCountsOnly(t *testing.T) {
	var logs bytes.Buffer
	st := &stubEraser{got: domain.Erased{Addresses: 1, Validations: 2, Checks: 3}}
	got, err := usecase.NewEraseAddress(st, slog.New(slog.NewJSONHandler(&logs, nil))).Run(context.Background(), "an-id")
	require.NoError(t, err)
	assert.Equal(t, st.got, got)
	assert.Equal(t, "an-id", st.id)
	assert.Contains(t, logs.String(), `"validations":2`)
	assert.NotContains(t, logs.String(), "an-id")
}

func TestEraseAddressOfNothingIsUnknown(t *testing.T) {
	var logs bytes.Buffer
	_, err := usecase.NewEraseAddress(&stubEraser{}, slog.New(slog.NewJSONHandler(&logs, nil))).Run(context.Background(), "x")
	assert.ErrorIs(t, err, domain.ErrUnknownAddress)
	assert.Empty(t, logs.String())
}

func TestEraseAddressPassesAStoreFailureOn(t *testing.T) {
	boom := errors.New("boom")
	_, err := usecase.NewEraseAddress(&stubEraser{err: boom}, slog.Default()).Run(context.Background(), "x")
	assert.ErrorIs(t, err, boom)
}
