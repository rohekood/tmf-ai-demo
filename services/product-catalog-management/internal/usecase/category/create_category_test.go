package category

import (
	"context"
	"testing"
	"tmf/services/product-catalog-management/internal/adapter/repository"

	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

func TestCreateCategory_Execute(t *testing.T) {
	mockRepo := new(MockCategoryRepo)
	mockPub := new(MockEventPublisher)
	useCase := NewCreateCategory(mockRepo, mockPub, &repository.NoOpTransactionManager{})

	input := ports.CreateCategoryInput{
		Name:        "Smartphones",
		Description: "A test category",
		IsRoot:      true,
	}

	mockRepo.On("Create", mock.Anything, mock.MatchedBy(func(c *domain.Category) bool {
		return c.Name == "Smartphones" && c.CatalogID == nil && c.ParentID == nil
	})).Return(nil)

	mockPub.On("PublishCategoryCreated", mock.Anything, mock.MatchedBy(func(e domain.CategoryCreatedEvent) bool {
		return e.Category.Name == "Smartphones"
	})).Return(nil)

	// The reply is the row read back from storage, so a first delivery replies in the same
	// shape as a redelivery.
	stored := &domain.Category{ID: "stored-id", Name: "Smartphones"}
	mockRepo.On("Get", mock.Anything, mock.Anything).Return(stored, nil)

	ctx := context.Background()
	result, err := useCase.Execute(ctx, input)

	assert.NoError(t, err)
	assert.Same(t, stored, result, "replies with the stored row")
	assert.Equal(t, "Smartphones", result.Name)

	mockRepo.AssertExpectations(t)
	mockPub.AssertExpectations(t)
}
