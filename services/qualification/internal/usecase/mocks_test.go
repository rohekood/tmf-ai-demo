package usecase

import (
	"context"
	"encoding/json"
	"testing"
	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/core/ports"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type MockGISClient struct {
	mock.Mock
}

func (m *MockGISClient) CheckPolygon(ctx context.Context, addr domain.Address) (bool, error) {
	args := m.Called(ctx, addr)
	return args.Bool(0), args.Error(1)
}

type MockInventoryClient struct {
	mock.Mock
}

func (m *MockInventoryClient) GetPortCapacity(ctx context.Context, addr domain.Address) (int, error) {
	args := m.Called(ctx, addr)
	return args.Int(0), args.Error(1)
}

type MockCatalogClient struct {
	mock.Mock
}

func (m *MockCatalogClient) GetOffersByCategory(ctx context.Context, category string) ([]domain.EligibleCategory, error) {
	args := m.Called(ctx, category)
	if args.Get(0) != nil {
		return args.Get(0).([]domain.EligibleCategory), args.Error(1)
	}
	return nil, args.Error(1)
}

// fakeStore stands in for the session repository, the outbox repository and the transaction
// manager at once. Run keeps what fn wrote only when fn succeeds (commit) and drops it otherwise
// (rollback); a failing store (err) rejects every write.
type fakeStore struct {
	ports.SessionRepository // only CreateIfAbsent is used by the use case
	err                     error
	addErr                  error // only the outbox write fails
	exists                  bool  // CreateIfAbsent finds the session already stored
	sessions                []*domain.QualificationSession
	events                  []domain.OutboxEvent
	ctxErr                  error
	runs                    int
}

func (f *fakeStore) Run(ctx context.Context, fn func(ctx context.Context) error) error {
	f.runs++
	sessions, events := len(f.sessions), len(f.events)
	if err := fn(ctx); err != nil {
		f.sessions, f.events = f.sessions[:sessions], f.events[:events]
		return err
	}
	return nil
}

func (f *fakeStore) CreateIfAbsent(ctx context.Context, session *domain.QualificationSession) (bool, error) {
	f.ctxErr = ctx.Err()
	if f.err != nil {
		return false, f.err
	}
	if f.exists {
		return false, nil
	}
	f.sessions = append(f.sessions, session)
	return true, nil
}

func (f *fakeStore) Add(ctx context.Context, event domain.OutboxEvent) error {
	f.ctxErr = ctx.Err()
	if f.err != nil {
		return f.err
	}
	if f.addErr != nil {
		return f.addErr
	}
	f.events = append(f.events, event)
	return nil
}

// result decodes the single recorded evt.qual.checked payload.
func (f *fakeStore) result(t *testing.T) domain.EligibilityResult {
	t.Helper()
	require.Len(t, f.events, 1)
	require.Equal(t, "evt.qual.checked", f.events[0].RoutingKey)
	require.Equal(t, domain.OutboxStatusPending, f.events[0].Status)
	var r domain.EligibilityResult
	require.NoError(t, json.Unmarshal(f.events[0].Payload, &r))
	return r
}

type MockCustomerPricingClient struct{}

func (m *MockCustomerPricingClient) GetCustomer(ctx context.Context, customerID string) (*ports.Customer, error) {
	return &ports.Customer{
		ID:      customerID,
		Tier:    "Standard",
		Segment: "Residential",
		Status:  "Active",
	}, nil
}

type MockCatalogPricingClient struct{}

func (m *MockCatalogPricingClient) GetOffering(ctx context.Context, offeringID string) (*ports.Offering, error) {
	return &ports.Offering{
		ID:        offeringID,
		Name:      "Test Offering",
		BasePrice: 100.0,
		Currency:  "EUR",
	}, nil
}
