package offering

import (
	"context"
	"errors"
	"testing"
	"time"

	"tmf/services/product-catalog-management/internal/adapter/repository"
	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func republishFixture() (*MockOfferingRepo, *MockEventPublisher, ports.RepublishProductOfferingsUseCase) {
	repo, pub := new(MockOfferingRepo), new(MockEventPublisher)
	return repo, pub, NewRepublishProductOfferingsUseCase(repo, pub, &repository.NoOpTransactionManager{})
}

func priced(id string, types ...string) *domain.ProductOffering {
	o := &domain.ProductOffering{ID: id, Name: id, LastUpdate: time.Unix(1000, 0).UTC()}
	for _, t := range types {
		o.ProductOfferingPrice = append(o.ProductOfferingPrice, domain.ProductOfferingPrice{PriceType: t})
	}
	return o
}

func TestRepublish_EveryOfferingIsStampedAndPublished(t *testing.T) {
	repo, pub, uc := republishFixture()
	a, b := priced("a", "recurring"), priced("b", "usage")
	repo.On("List", mock.Anything, map[string]any(nil)).Return([]*domain.ProductOffering{a, b}, nil)
	repo.On("GetForUpdate", mock.Anything, "a").Return(a, nil)
	repo.On("GetForUpdate", mock.Anything, "b").Return(b, nil)
	repo.On("Update", mock.Anything, mock.Anything).Return(nil)
	pub.On("PublishProductOfferingUpdated", mock.Anything, mock.Anything).Return(nil)

	before := time.Now().UTC()
	res, err := uc.Execute(context.Background(), ports.RepublishProductOfferingsInput{})

	require.NoError(t, err)
	assert.Equal(t, 2, res.Republished)
	repo.AssertNumberOfCalls(t, "Update", 2)
	pub.AssertNumberOfCalls(t, "PublishProductOfferingUpdated", 2)
	// The replica keeps only a newer event: the stamp must move forward.
	assert.False(t, a.LastUpdate.Before(before), "lastUpdate must be fresh, got %v", a.LastUpdate)
	assert.False(t, b.LastUpdate.Before(before))
	ev := pub.Calls[0].Arguments.Get(1).(domain.ProductOfferingUpdatedEvent)
	assert.Same(t, a, ev.ProductOffering)
}

func TestRepublish_UsagePricesOnlySkipsTheOthers(t *testing.T) {
	repo, pub, uc := republishFixture()
	flat, usage := priced("flat", "recurring", "one_time"), priced("usage", "recurring", "usage")
	repo.On("List", mock.Anything, mock.Anything).Return([]*domain.ProductOffering{flat, usage}, nil)
	repo.On("GetForUpdate", mock.Anything, "usage").Return(usage, nil)
	repo.On("Update", mock.Anything, usage).Return(nil)
	pub.On("PublishProductOfferingUpdated", mock.Anything, mock.Anything).Return(nil)

	res, err := uc.Execute(context.Background(), ports.RepublishProductOfferingsInput{UsagePricesOnly: true})

	require.NoError(t, err)
	assert.Equal(t, 1, res.Republished)
	repo.AssertNotCalled(t, "GetForUpdate", mock.Anything, "flat")
	assert.Equal(t, time.Unix(1000, 0).UTC(), flat.LastUpdate, "a skipped offering is untouched")
}

func TestRepublish_AnOfferingDeletedMeanwhileIsSkipped(t *testing.T) {
	repo, pub, uc := republishFixture()
	gone, kept := priced("gone"), priced("kept")
	repo.On("List", mock.Anything, mock.Anything).Return([]*domain.ProductOffering{gone, kept}, nil)
	repo.On("GetForUpdate", mock.Anything, "gone").Return((*domain.ProductOffering)(nil), domain.ErrNotFound)
	repo.On("GetForUpdate", mock.Anything, "kept").Return(kept, nil)
	repo.On("Update", mock.Anything, kept).Return(nil)
	pub.On("PublishProductOfferingUpdated", mock.Anything, mock.Anything).Return(nil)

	res, err := uc.Execute(context.Background(), ports.RepublishProductOfferingsInput{})

	require.NoError(t, err)
	assert.Equal(t, 1, res.Republished)
}

func TestRepublish_FailuresStopTheRunAndSayHowFarItGot(t *testing.T) {
	boom := errors.New("boom")
	cases := map[string]func(*MockOfferingRepo, *MockEventPublisher, *domain.ProductOffering){
		"list": func(r *MockOfferingRepo, _ *MockEventPublisher, _ *domain.ProductOffering) {
			r.On("List", mock.Anything, mock.Anything).Return([]*domain.ProductOffering(nil), boom)
		},
		"get": func(r *MockOfferingRepo, _ *MockEventPublisher, o *domain.ProductOffering) {
			r.On("List", mock.Anything, mock.Anything).Return([]*domain.ProductOffering{o}, nil)
			r.On("GetForUpdate", mock.Anything, o.ID).Return((*domain.ProductOffering)(nil), boom)
		},
		"update": func(r *MockOfferingRepo, _ *MockEventPublisher, o *domain.ProductOffering) {
			r.On("List", mock.Anything, mock.Anything).Return([]*domain.ProductOffering{o}, nil)
			r.On("GetForUpdate", mock.Anything, o.ID).Return(o, nil)
			r.On("Update", mock.Anything, o).Return(boom)
		},
		"publish": func(r *MockOfferingRepo, p *MockEventPublisher, o *domain.ProductOffering) {
			r.On("List", mock.Anything, mock.Anything).Return([]*domain.ProductOffering{o}, nil)
			r.On("GetForUpdate", mock.Anything, o.ID).Return(o, nil)
			r.On("Update", mock.Anything, o).Return(nil)
			p.On("PublishProductOfferingUpdated", mock.Anything, mock.Anything).Return(boom)
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			repo, pub, uc := republishFixture()
			setup(repo, pub, priced("x"))
			res, err := uc.Execute(context.Background(), ports.RepublishProductOfferingsInput{})
			require.ErrorIs(t, err, boom)
			assert.Zero(t, res.Republished)
			if name != "list" {
				assert.ErrorContains(t, err, "republish offering x after 0 done")
			}
		})
	}
}
