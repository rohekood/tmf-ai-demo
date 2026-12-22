package offering

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"
)

func TestCreateOffering_RejectsRetiredSpecification(t *testing.T) {
	ctx := context.Background()
	specRepo := new(MockSpecRepo)
	repo := new(MockOfferingRepo)
	specID := "spec-1"
	specRepo.On("Get", ctx, specID).Return(&domain.ProductSpecification{ID: specID, LifecycleStatus: domain.SpecLifecycleStatusRetired}, nil)
	uc := NewCreateProductOffering(repo, specRepo, nil, &repository.NoOpTransactionManager{})

	res, err := uc.Execute(ctx, ports.CreateProductOfferingInput{Name: "Offer", ProductSpecID: &specID})

	assert.ErrorIs(t, err, domain.ErrInvalidInput)
	assert.Nil(t, res)
	repo.AssertNotCalled(t, "Create")
}

func TestGetOffering_PropagatesRepositoryError(t *testing.T) {
	ctx := context.Background()
	repo := new(MockOfferingRepo)
	repo.On("Get", ctx, "1").Return((*domain.ProductOffering)(nil), domain.ErrNotFound)
	uc := NewGetProductOffering(repo, new(MockSpecRepo), new(MockCategoryRepoLocal))

	res, err := uc.Execute(ctx, ports.GetProductOfferingInput{ID: "1", Enrich: true})

	assert.ErrorIs(t, err, domain.ErrNotFound)
	assert.Nil(t, res)
}

func TestUpdateOffering_ActivationFailures(t *testing.T) {
	ctx := context.Background()
	tm := &repository.NoOpTransactionManager{}
	active := domain.LifecycleStatusActive
	specID := "spec-1"
	draft := func() *domain.ProductOffering {
		return &domain.ProductOffering{ID: "1", Name: "Offer", LifecycleStatus: domain.LifecycleStatusDraft, ProductSpecificationID: &specID}
	}

	t.Run("specification lookup fails", func(t *testing.T) {
		repo := new(MockOfferingRepo)
		specRepo := new(MockSpecRepo)
		repo.On("Get", ctx, "1").Return(draft(), nil)
		specRepo.On("Get", ctx, specID).Return((*domain.ProductSpecification)(nil), errors.New("spec lookup failed"))
		uc := NewUpdateProductOfferingUseCase(repo, specRepo, nil, tm)

		_, err := uc.Execute(ctx, ports.UpdateProductOfferingInput{ID: "1", LifecycleStatus: &active})

		assert.EqualError(t, err, "spec lookup failed")
		repo.AssertNotCalled(t, "Update")
	})

	t.Run("specification is retired", func(t *testing.T) {
		repo := new(MockOfferingRepo)
		specRepo := new(MockSpecRepo)
		repo.On("Get", ctx, "1").Return(draft(), nil)
		specRepo.On("Get", ctx, specID).Return(&domain.ProductSpecification{ID: specID, LifecycleStatus: domain.SpecLifecycleStatusRetired}, nil)
		uc := NewUpdateProductOfferingUseCase(repo, specRepo, nil, tm)

		_, err := uc.Execute(ctx, ports.UpdateProductOfferingInput{ID: "1", LifecycleStatus: &active})

		assert.ErrorIs(t, err, domain.ErrInvalidInput)
		repo.AssertNotCalled(t, "Update")
	})
}

func TestUpdateOffering_RejectsEmptyNameWithoutPersisting(t *testing.T) {
	ctx := context.Background()
	repo := new(MockOfferingRepo)
	repo.On("Get", ctx, "1").Return(&domain.ProductOffering{ID: "1", Name: "Offer", LifecycleStatus: domain.LifecycleStatusDraft}, nil)
	uc := NewUpdateProductOfferingUseCase(repo, nil, nil, &repository.NoOpTransactionManager{})
	empty := ""

	_, err := uc.Execute(ctx, ports.UpdateProductOfferingInput{ID: "1", Name: &empty})

	assert.ErrorIs(t, err, domain.ErrInvalidInput)
	repo.AssertNotCalled(t, "Update")
}

func TestValidateLifecycleTransition_SameStatusIsAlwaysAllowed(t *testing.T) {
	for _, s := range []string{domain.LifecycleStatusDraft, domain.LifecycleStatusActive, domain.LifecycleStatusSuspended, domain.LifecycleStatusRetired} {
		assert.NoError(t, validateLifecycleTransition(s, s), s)
	}
}

func TestUpdateOffering_RejectsUnsafeAttachmentURLWithoutPersisting(t *testing.T) {
	ctx := context.Background()
	repo := new(MockOfferingRepo)
	repo.On("Get", ctx, "1").Return(&domain.ProductOffering{ID: "1", Name: "Offer", LifecycleStatus: domain.LifecycleStatusDraft}, nil)
	uc := NewUpdateProductOfferingUseCase(repo, nil, nil, &repository.NoOpTransactionManager{})

	_, err := uc.Execute(ctx, ports.UpdateProductOfferingInput{ID: "1", Attachments: []domain.Attachment{{Name: "x", URL: "javascript:alert(1)"}}})

	assert.ErrorIs(t, err, domain.ErrInvalidInput)
	repo.AssertNotCalled(t, "Update")
}

func TestCreateOffering_RejectsUnsafeAttachmentURLWithoutPersisting(t *testing.T) {
	ctx := context.Background()
	repo := new(MockOfferingRepo)
	uc := NewCreateProductOffering(repo, nil, nil, &repository.NoOpTransactionManager{})

	_, err := uc.Execute(ctx, ports.CreateProductOfferingInput{Name: "Offer", Attachments: []domain.Attachment{{Name: "x", URL: "data:text/html,<script>"}}})

	assert.ErrorIs(t, err, domain.ErrInvalidInput)
	repo.AssertNotCalled(t, "Create")
}
