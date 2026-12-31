package offering

import (
	"context"
	"testing"

	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// mismatchedFeeOffering is stored with a one_time fee in another currency than the recurring
// price, which earlier code allowed.
func mismatchedFeeOffering() *domain.ProductOffering {
	return &domain.ProductOffering{
		ID: "off-1", Name: "Old", LifecycleStatus: domain.LifecycleStatusActive,
		ProductOfferingPrice: []domain.ProductOfferingPrice{
			{PriceType: "recurring", Price: domain.Money{Value: 1, Unit: "EUR"}},
			{PriceType: "one_time", Price: domain.Money{Value: 99, Unit: "USD"}},
		},
	}
}

func TestUpdateOffering_FeeCurrencyCheckedOnlyWhenPricesReplaced(t *testing.T) {
	retired := domain.LifecycleStatusRetired
	tests := []struct {
		name    string
		input   ports.UpdateProductOfferingInput
		wantErr bool
	}{
		{"rename of a stored mismatched offering", ports.UpdateProductOfferingInput{ID: "off-1", Name: new("New")}, false},
		{"retire of a stored mismatched offering", ports.UpdateProductOfferingInput{ID: "off-1", LifecycleStatus: &retired}, false},
		{"replacing prices with a mismatched fee", ports.UpdateProductOfferingInput{ID: "off-1", Prices: []domain.ProductOfferingPrice{
			{PriceType: "recurring", Price: domain.Money{Value: 1, Unit: "EUR"}},
			{PriceType: "one_time", Price: domain.Money{Value: 5, Unit: "USD"}},
		}}, true},
		{"replacing prices with a matching fee", ports.UpdateProductOfferingInput{ID: "off-1", Prices: []domain.ProductOfferingPrice{
			{PriceType: "recurring", Price: domain.Money{Value: 1, Unit: "EUR"}},
			{PriceType: "one_time", Price: domain.Money{Value: 5, Unit: "EUR"}},
		}}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mockRepo := new(MockOfferingRepo)
			mockPub := new(MockEventPublisher)
			uc := NewUpdateProductOfferingUseCase(mockRepo, new(MockSpecRepo), mockPub, &repository.NoOpTransactionManager{})
			mockRepo.On("Get", mock.Anything, "off-1").Return(mismatchedFeeOffering(), nil).Once()
			if !tc.wantErr {
				mockRepo.On("Update", mock.Anything, mock.Anything).Return(nil).Once()
				mockPub.On("PublishProductOfferingUpdated", mock.Anything, mock.Anything).Return(nil).Once()
			}

			_, err := uc.Execute(context.Background(), tc.input)

			if tc.wantErr {
				assert.ErrorIs(t, err, domain.ErrInvalidInput)
				mockRepo.AssertNotCalled(t, "Update", mock.Anything, mock.Anything)
			} else {
				assert.NoError(t, err)
				mockRepo.AssertNumberOfCalls(t, "Update", 1)
			}
		})
	}
}
