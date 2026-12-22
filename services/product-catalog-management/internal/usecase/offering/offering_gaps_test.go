package offering

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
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

// A legacy unsafe attachment (stored before url validation) must not block an update that does
// not touch the attachments; replacing the attachments still validates the new ones.
func TestUpdateOffering_LegacyUnsafeAttachmentDoesNotBlockUnrelatedUpdate(t *testing.T) {
	ctx := context.Background()
	legacy := func() *domain.ProductOffering {
		return &domain.ProductOffering{ID: "1", Name: "Offer", LifecycleStatus: domain.LifecycleStatusDraft,
			Attachments: []domain.Attachment{{ID: "a", Name: "old", URL: "javascript:alert(1)"}}}
	}
	t.Run("rename keeps the stored attachment", func(t *testing.T) {
		repo := new(MockOfferingRepo)
		pub := new(MockEventPublisher)
		repo.On("Get", ctx, "1").Return(legacy(), nil)
		repo.On("Update", ctx, mock.Anything).Return(nil)
		pub.On("PublishProductOfferingUpdated", mock.Anything, mock.Anything).Return(nil)
		uc := NewUpdateProductOfferingUseCase(repo, nil, pub, &repository.NoOpTransactionManager{})

		got, err := uc.Execute(ctx, ports.UpdateProductOfferingInput{ID: "1", Name: new("Renamed")})

		assert.NoError(t, err)
		assert.Equal(t, "Renamed", got.Name)
		assert.Equal(t, "javascript:alert(1)", got.Attachments[0].URL, "left as stored")
		repo.AssertCalled(t, "Update", ctx, mock.Anything)
	})
	t.Run("an invalid name is still rejected", func(t *testing.T) {
		repo := new(MockOfferingRepo)
		repo.On("Get", ctx, "1").Return(legacy(), nil)
		uc := NewUpdateProductOfferingUseCase(repo, nil, nil, &repository.NoOpTransactionManager{})

		_, err := uc.Execute(ctx, ports.UpdateProductOfferingInput{ID: "1", Name: new("")})

		assert.ErrorIs(t, err, domain.ErrInvalidInput)
		repo.AssertNotCalled(t, "Update")
	})
	t.Run("replacing the attachments with a fixed one succeeds", func(t *testing.T) {
		repo := new(MockOfferingRepo)
		pub := new(MockEventPublisher)
		repo.On("Get", ctx, "1").Return(legacy(), nil)
		repo.On("Update", ctx, mock.Anything).Return(nil)
		pub.On("PublishProductOfferingUpdated", mock.Anything, mock.Anything).Return(nil)
		uc := NewUpdateProductOfferingUseCase(repo, nil, pub, &repository.NoOpTransactionManager{})

		_, err := uc.Execute(ctx, ports.UpdateProductOfferingInput{ID: "1", Attachments: []domain.Attachment{{Name: "ok", URL: "https://example.com/a"}}})

		assert.NoError(t, err)
	})
}

// An edit that echoes the stored (legacy unsafe) attachments back unchanged succeeds; a changed
// or new unsafe attachment is still rejected, even one that differs from a stored one by a
// single field.
func TestUpdateOffering_EchoedLegacyAttachment(t *testing.T) {
	ctx := context.Background()
	stored := func() []domain.Attachment {
		return []domain.Attachment{{ID: "a", Name: "old", Description: "d", URL: "javascript:alert(1)", Type: "Picture"}}
	}
	run := func(t *testing.T, in []domain.Attachment) (*domain.ProductOffering, error) {
		repo := new(MockOfferingRepo)
		pub := new(MockEventPublisher)
		repo.On("Get", ctx, "1").Return(&domain.ProductOffering{ID: "1", Name: "Offer", LifecycleStatus: domain.LifecycleStatusDraft, Attachments: stored()}, nil)
		repo.On("Update", ctx, mock.Anything).Return(nil).Maybe()
		pub.On("PublishProductOfferingUpdated", mock.Anything, mock.Anything).Return(nil).Maybe()
		uc := NewUpdateProductOfferingUseCase(repo, nil, pub, &repository.NoOpTransactionManager{})
		got, err := uc.Execute(ctx, ports.UpdateProductOfferingInput{ID: "1", Attachments: in})
		if err != nil {
			repo.AssertNotCalled(t, "Update")
		}
		return got, err
	}
	t.Run("an echoed legacy attachment succeeds", func(t *testing.T) {
		got, err := run(t, stored())
		assert.NoError(t, err)
		assert.Equal(t, stored(), got.Attachments)
	})
	t.Run("echo plus a new safe attachment succeeds", func(t *testing.T) {
		_, err := run(t, append(stored(), domain.Attachment{Name: "new", URL: "https://example.com/a.pdf"}))
		assert.NoError(t, err)
	})
	t.Run("echo plus a new unsafe attachment is rejected", func(t *testing.T) {
		_, err := run(t, append(stored(), domain.Attachment{Name: "new", URL: "data:text/html,x"}))
		assert.ErrorIs(t, err, domain.ErrInvalidInput)
	})
	t.Run("a changed unsafe url is rejected", func(t *testing.T) {
		in := stored()
		in[0].URL = "javascript:alert(2)"
		_, err := run(t, in)
		assert.ErrorIs(t, err, domain.ErrInvalidInput)
	})
	t.Run("a changed name with the same unsafe url is rejected", func(t *testing.T) {
		in := stored()
		in[0].Name = "renamed"
		_, err := run(t, in)
		assert.ErrorIs(t, err, domain.ErrInvalidInput)
	})
	t.Run("an unsafe attachment without the stored id is rejected", func(t *testing.T) {
		in := stored()
		in[0].ID = ""
		_, err := run(t, in)
		assert.ErrorIs(t, err, domain.ErrInvalidInput)
	})
}
