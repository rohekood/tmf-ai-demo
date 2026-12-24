package offering

import (
	"context"
	"testing"
	"time"

	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

func TestUpdateOffering_Execute(t *testing.T) {
	mockRepo := new(MockOfferingRepo)
	mockSpecRepo := new(MockSpecRepo)
	mockPub := new(MockEventPublisher)

	useCase := NewUpdateProductOfferingUseCase(mockRepo, mockSpecRepo, mockPub, &repository.NoOpTransactionManager{})

	offeringID := "off-123"
	specID := "spec-123"

	tests := []struct {
		name        string
		input       ports.UpdateProductOfferingInput
		setupMocks  func()
		expectedErr error
	}{
		{
			name: "Success: Draft to Active",
			input: ports.UpdateProductOfferingInput{
				ID:              offeringID,
				LifecycleStatus: new(domain.LifecycleStatusActive),
			},
			setupMocks: func() {
				mockRepo.On("Get", mock.Anything, offeringID).Return(&domain.ProductOffering{
					ID:                     offeringID,
					LifecycleStatus:        domain.LifecycleStatusDraft,
					ProductSpecificationID: &specID,
					Name:                   "Test Offering",
				}, nil).Once()

				// Spec Check
				mockSpecRepo.On("Get", mock.Anything, specID).Return(&domain.ProductSpecification{
					ID:              specID,
					LifecycleStatus: domain.SpecLifecycleStatusActive,
				}, nil).Once()

				mockRepo.On("Update", mock.Anything, mock.MatchedBy(func(o *domain.ProductOffering) bool {
					return o.LifecycleStatus == domain.LifecycleStatusActive
				})).Return(nil).Once()

				mockPub.On("PublishProductOfferingUpdated", mock.Anything, mock.Anything).Return(nil).Once()
			},
			expectedErr: nil,
		},
		{
			name: "Failure: Invalid Transition (Retired -> Active)",
			input: ports.UpdateProductOfferingInput{
				ID:              offeringID,
				LifecycleStatus: new(domain.LifecycleStatusActive),
			},
			setupMocks: func() {
				mockRepo.On("Get", mock.Anything, offeringID).Return(&domain.ProductOffering{
					ID:              offeringID,
					LifecycleStatus: domain.LifecycleStatusRetired,
					Name:            "Test Offering",
				}, nil).Once()
			},
			expectedErr: domain.ErrInvalidInput,
		},
		{
			name: "Failure: Spec is Retired on Activation",
			input: ports.UpdateProductOfferingInput{
				ID:              offeringID,
				LifecycleStatus: new(domain.LifecycleStatusActive),
			},
			setupMocks: func() {
				mockRepo.On("Get", mock.Anything, offeringID).Return(&domain.ProductOffering{
					ID:                     offeringID,
					LifecycleStatus:        domain.LifecycleStatusDraft,
					ProductSpecificationID: &specID,
					Name:                   "Test Offering",
				}, nil).Once()

				mockSpecRepo.On("Get", mock.Anything, specID).Return(&domain.ProductSpecification{
					ID:              specID,
					LifecycleStatus: domain.SpecLifecycleStatusRetired,
				}, nil).Once()
			},
			expectedErr: domain.ErrInvalidInput,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.setupMocks()
			ctx := context.Background()
			_, err := useCase.Execute(ctx, tt.input)

			if tt.expectedErr != nil {
				assert.ErrorIs(t, err, tt.expectedErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// The one-off backfill of Pricing's replica (services/pricing/docs/ARCHITECTURE.md 3a) re-saves
// each offering unchanged and relies on it publishing evt.catalog.offering.updated, with a fresh
// lastUpdate so the replica's order check accepts it.
func TestUpdateOffering_ResavingUnchangedStillPublishesWithAFreshLastUpdate(t *testing.T) {
	mockRepo := new(MockOfferingRepo)
	mockPub := new(MockEventPublisher)
	useCase := NewUpdateProductOfferingUseCase(mockRepo, new(MockSpecRepo), mockPub, &repository.NoOpTransactionManager{})

	stored := time.Now().UTC().Add(-24 * time.Hour)
	mockRepo.On("Get", mock.Anything, "off-1").Return(&domain.ProductOffering{
		ID: "off-1", Name: "Same", LifecycleStatus: domain.LifecycleStatusActive, LastUpdate: stored,
	}, nil).Once()
	mockRepo.On("Update", mock.Anything, mock.Anything).Return(nil).Once()
	var published *domain.ProductOffering
	mockPub.On("PublishProductOfferingUpdated", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		published = args.Get(1).(domain.ProductOfferingUpdatedEvent).ProductOffering
	}).Return(nil).Once()

	_, err := useCase.Execute(context.Background(), ports.UpdateProductOfferingInput{ID: "off-1", Name: new("Same")})

	assert.NoError(t, err)
	mockPub.AssertNumberOfCalls(t, "PublishProductOfferingUpdated", 1)
	assert.True(t, published.LastUpdate.After(stored), "lastUpdate must be restamped")
}
