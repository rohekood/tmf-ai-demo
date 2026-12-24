package offering

import (
	"context"
	"testing"
	"time"

	"tmf/services/product-catalog-management/internal/core/domain"
	"tmf/services/product-catalog-management/internal/core/ports"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// txStartTM records when the transaction began (after a pause, so a timestamp taken before Run
// is measurably older) and runs fn.
type txStartTM struct{ start time.Time }

func (tm *txStartTM) Run(ctx context.Context, fn func(ctx context.Context) error) error {
	time.Sleep(2 * time.Millisecond)
	tm.start = time.Now().UTC()
	return fn(ctx)
}

// lastUpdate is stamped inside the transaction, like a delete's deletedAt, so an update in flight
// across a delete cannot carry a lastUpdate older than the delete's deletedAt.
func TestCreateOffering_LastUpdateIsStampedInsideTheTransaction(t *testing.T) {
	repo, specRepo, pub := new(MockOfferingRepo), new(MockSpecRepo), new(MockEventPublisher)
	tm := &txStartTM{}
	uc := NewCreateProductOffering(repo, specRepo, pub, tm)

	var stampedAtCreate, publishedLastUpdate time.Time
	repo.On("Create", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		stampedAtCreate = args.Get(1).(*domain.ProductOffering).LastUpdate
	}).Return(nil)
	pub.On("PublishProductOfferingCreated", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		publishedLastUpdate = args.Get(1).(domain.ProductOfferingCreatedEvent).ProductOffering.LastUpdate
	}).Return(nil)
	repo.On("Get", mock.Anything, mock.Anything).Return(&domain.ProductOffering{}, nil)

	_, err := uc.Execute(context.Background(), ports.CreateProductOfferingInput{
		Name: "Plan", LifecycleStatus: "Draft",
		Prices: []domain.ProductOfferingPrice{{PriceType: "recurring", Price: domain.Money{Value: 5, Unit: "EUR"}}},
	})
	assert.NoError(t, err)
	assert.False(t, stampedAtCreate.Before(tm.start), "lastUpdate %s predates the transaction start %s", stampedAtCreate, tm.start)
	assert.Equal(t, stampedAtCreate, publishedLastUpdate, "the event carries the stamped value")
}

func TestUpdateOffering_LastUpdateIsStampedInsideTheTransaction(t *testing.T) {
	repo, specRepo, pub := new(MockOfferingRepo), new(MockSpecRepo), new(MockEventPublisher)
	tm := &txStartTM{}
	uc := NewUpdateProductOfferingUseCase(repo, specRepo, pub, tm)

	repo.On("Get", mock.Anything, "o1").Return(&domain.ProductOffering{
		ID: "o1", Name: "Plan", LifecycleStatus: domain.LifecycleStatusDraft,
		LastUpdate: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
	}, nil)
	var stampedAtUpdate, publishedLastUpdate time.Time
	repo.On("Update", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		stampedAtUpdate = args.Get(1).(*domain.ProductOffering).LastUpdate
	}).Return(nil)
	pub.On("PublishProductOfferingUpdated", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		publishedLastUpdate = args.Get(1).(domain.ProductOfferingUpdatedEvent).ProductOffering.LastUpdate
	}).Return(nil)

	_, err := uc.Execute(context.Background(), ports.UpdateProductOfferingInput{ID: "o1", Name: new("Renamed")})
	assert.NoError(t, err)
	assert.False(t, stampedAtUpdate.Before(tm.start), "lastUpdate %s predates the transaction start %s", stampedAtUpdate, tm.start)
	assert.Equal(t, stampedAtUpdate, publishedLastUpdate)
}
