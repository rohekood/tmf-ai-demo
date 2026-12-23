package catalog

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

func newCreateCatalogRedelivery() (*CreateCatalog, *MockCatalogRepo) {
	repo := new(MockCatalogRepo)
	pub := new(MockEventPublisher)
	return NewCreateCatalog(repo, pub, &repository.NoOpTransactionManager{}), repo
}

// A redelivered create (same derived id) hits the primary key; the use case replies with the
// stored row instead of a conflict.
func TestCreateCatalog_RedeliveryReturnsExistingRow(t *testing.T) {
	uc, repo := newCreateCatalogRedelivery()
	input := ports.CreateCatalogInput{Name: "C"}
	input.ID = "derived-id"
	existing := &domain.Catalog{ID: "derived-id"}
	repo.On("Create", mock.Anything, mock.Anything).Return(domain.ErrAlreadyExists)
	repo.On("Get", mock.Anything, "derived-id").Return(existing, nil)

	got, err := uc.Execute(context.Background(), input)

	assert.NoError(t, err)
	assert.Same(t, existing, got)
}

func TestCreateCatalog_RedeliveryGetFailureReturnsOriginalError(t *testing.T) {
	uc, repo := newCreateCatalogRedelivery()
	input := ports.CreateCatalogInput{Name: "C"}
	input.ID = "derived-id"
	getErr := errors.New("db down")
	repo.On("Create", mock.Anything, mock.Anything).Return(domain.ErrAlreadyExists)
	repo.On("Get", mock.Anything, "derived-id").Return((*domain.Catalog)(nil), getErr)

	got, err := uc.Execute(context.Background(), input)

	assert.ErrorIs(t, err, domain.ErrAlreadyExists)
	assert.NotErrorIs(t, err, getErr)
	assert.Nil(t, got)
}

// Without an id the id is random, so a primary key conflict is not a redelivery: it is returned.
func TestCreateCatalog_ConflictWithoutIDIsReturned(t *testing.T) {
	uc, repo := newCreateCatalogRedelivery()
	repo.On("Create", mock.Anything, mock.Anything).Return(domain.ErrAlreadyExists)

	got, err := uc.Execute(context.Background(), ports.CreateCatalogInput{Name: "C"})

	assert.ErrorIs(t, err, domain.ErrAlreadyExists)
	assert.Nil(t, got)
	repo.AssertNotCalled(t, "Get", mock.Anything, mock.Anything)
}

var _ ports.CreateCatalogUseCase = (*CreateCatalog)(nil)

// captureWarnings routes the default slog logger into a buffer for the test.
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// The create committed but the read-back failed: the caller still gets the entity that was built,
// not an error for a create that succeeded.
func TestCreateCatalog_FirstDeliveryFallsBackToBuiltEntityWhenReadBackFails(t *testing.T) {
	logs := captureWarnings(t)
	uc, repo := newCreateCatalogRedelivery()
	input := ports.CreateCatalogInput{Name: "C"}
	repo.On("Create", mock.Anything, mock.Anything).Return(nil)
	repo.On("Get", mock.Anything, mock.Anything).Return((*domain.Catalog)(nil), errors.New("db down"))
	uc.publisher.(*MockEventPublisher).On("PublishCatalogCreated", mock.Anything, mock.Anything).Return(nil)

	got, err := uc.Execute(context.Background(), input)

	assert.NoError(t, err)
	assert.NotNil(t, got)
	assert.Equal(t, input.Name, got.Name)
	assert.Contains(t, logs.String(), "level=WARN", "the silent fallback is logged")
	assert.Contains(t, logs.String(), "read-back failed")
	assert.Contains(t, logs.String(), "id="+got.ID, "the warning names the entity")
	assert.Contains(t, logs.String(), "db down", "the warning carries the error")
}
