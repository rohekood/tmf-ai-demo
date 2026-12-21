package category

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"
)

func TestUpdateCategory_RejectsEmptyNameWithoutPersisting(t *testing.T) {
	ctx := context.Background()
	repo := new(MockCategoryRepo)
	pub := new(MockEventPublisher)
	repo.On("Get", ctx, "1").Return(&domain.Category{ID: "1", Name: "Old"}, nil)
	uc := NewUpdateCategoryUseCase(repo, pub, &repository.NoOpTransactionManager{})
	empty := ""

	res, err := uc.Execute(ctx, ports.UpdateCategoryInput{ID: "1", Name: &empty})

	assert.ErrorIs(t, err, domain.ErrInvalidInput)
	assert.Nil(t, res)
	repo.AssertNotCalled(t, "Update")
	pub.AssertNotCalled(t, "PublishCategoryUpdated")
}
