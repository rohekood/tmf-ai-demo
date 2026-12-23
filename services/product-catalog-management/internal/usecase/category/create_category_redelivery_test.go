package category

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

func newCreateCategoryRedelivery() (*CreateCategory, *MockCategoryRepo) {
	repo := new(MockCategoryRepo)
	pub := new(MockEventPublisher)
	return NewCreateCategory(repo, pub, &repository.NoOpTransactionManager{}), repo
}

// A redelivered create (same derived id) hits the primary key; the use case replies with the
// stored row instead of a conflict.
func TestCreateCategory_RedeliveryReturnsExistingRow(t *testing.T) {
	uc, repo := newCreateCategoryRedelivery()
	input := ports.CreateCategoryInput{Name: "C", IsRoot: true}
	input.ID = "derived-id"
	existing := &domain.Category{ID: "derived-id"}
	repo.On("Create", mock.Anything, mock.Anything).Return(domain.ErrAlreadyExists)
	repo.On("Get", mock.Anything, "derived-id").Return(existing, nil)

	got, err := uc.Execute(context.Background(), input)

	assert.NoError(t, err)
	assert.Same(t, existing, got)
}

func TestCreateCategory_RedeliveryGetFailureReturnsOriginalError(t *testing.T) {
	uc, repo := newCreateCategoryRedelivery()
	input := ports.CreateCategoryInput{Name: "C", IsRoot: true}
	input.ID = "derived-id"
	getErr := errors.New("db down")
	repo.On("Create", mock.Anything, mock.Anything).Return(domain.ErrAlreadyExists)
	repo.On("Get", mock.Anything, "derived-id").Return((*domain.Category)(nil), getErr)

	got, err := uc.Execute(context.Background(), input)

	assert.ErrorIs(t, err, domain.ErrAlreadyExists)
	assert.NotErrorIs(t, err, getErr)
	assert.Nil(t, got)
}

// Without an id the id is random, so a primary key conflict is not a redelivery: it is returned.
func TestCreateCategory_ConflictWithoutIDIsReturned(t *testing.T) {
	uc, repo := newCreateCategoryRedelivery()
	repo.On("Create", mock.Anything, mock.Anything).Return(domain.ErrAlreadyExists)

	got, err := uc.Execute(context.Background(), ports.CreateCategoryInput{Name: "C", IsRoot: true})

	assert.ErrorIs(t, err, domain.ErrAlreadyExists)
	assert.Nil(t, got)
	repo.AssertNotCalled(t, "Get", mock.Anything, mock.Anything)
}

var _ ports.CreateCategoryUseCase = (*CreateCategory)(nil)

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
func TestCreateCategory_FirstDeliveryFallsBackToBuiltEntityWhenReadBackFails(t *testing.T) {
	logs := captureWarnings(t)
	uc, repo := newCreateCategoryRedelivery()
	input := ports.CreateCategoryInput{Name: "C", IsRoot: true}
	repo.On("Create", mock.Anything, mock.Anything).Return(nil)
	repo.On("Get", mock.Anything, mock.Anything).Return((*domain.Category)(nil), errors.New("db down"))
	uc.publisher.(*MockEventPublisher).On("PublishCategoryCreated", mock.Anything, mock.Anything).Return(nil)

	got, err := uc.Execute(context.Background(), input)

	assert.NoError(t, err)
	assert.NotNil(t, got)
	assert.Equal(t, input.Name, got.Name)
	assert.Contains(t, logs.String(), "level=WARN", "the silent fallback is logged")
	assert.Contains(t, logs.String(), "read-back failed")
	assert.Contains(t, logs.String(), "id="+got.ID, "the warning names the entity")
	assert.Contains(t, logs.String(), "db down", "the warning carries the error")
}
