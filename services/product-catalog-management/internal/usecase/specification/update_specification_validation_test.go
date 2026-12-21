package specification

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"
)

func TestUpdateSpecification_RejectsEmptyNameWithoutPersisting(t *testing.T) {
	ctx := context.Background()
	repo := new(MockSpecificationRepo)
	pub := new(MockEventPublisher)
	repo.On("Get", ctx, "1").Return(&domain.ProductSpecification{ID: "1", Name: "Old", ProductNumber: "P1"}, nil)
	uc := NewUpdateProductSpecificationUseCase(repo, pub, &repository.NoOpTransactionManager{})
	empty := ""

	res, err := uc.Execute(ctx, ports.UpdateProductSpecificationInput{ID: "1", Name: &empty})

	assert.ErrorIs(t, err, domain.ErrInvalidInput)
	assert.Nil(t, res)
	repo.AssertNotCalled(t, "Update")
	pub.AssertNotCalled(t, "PublishProductSpecificationUpdated")
}
