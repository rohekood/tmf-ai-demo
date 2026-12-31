package rabbitmq

import (
	"context"
	"encoding/json"
	"testing"

	"tmf/services/party-management/internal/domain"

	testifymock "github.com/stretchr/testify/mock"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
)

// MockRepository implements domain.Repository for testing
type MockRepository struct {
	testifymock.Mock
}

func (m *MockRepository) GetParty(ctx context.Context, id string) (*domain.Party, error) {
	args := m.Called(ctx, id)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*domain.Party), args.Error(1)
}

func (m *MockRepository) CreateIndividual(ctx context.Context, ind *domain.Individual) error {
	args := m.Called(ctx, ind)
	return args.Error(0)
}

func (m *MockRepository) GetIndividual(ctx context.Context, id string) (*domain.Individual, error) {
	args := m.Called(ctx, id)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*domain.Individual), args.Error(1)
}

func (m *MockRepository) UpdateIndividual(ctx context.Context, ind *domain.Individual) error {
	args := m.Called(ctx, ind)
	return args.Error(0)
}

func (m *MockRepository) CreateOrganization(ctx context.Context, org *domain.Organization) error {
	args := m.Called(ctx, org)
	return args.Error(0)
}

func (m *MockRepository) GetOrganization(ctx context.Context, id string) (*domain.Organization, error) {
	args := m.Called(ctx, id)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*domain.Organization), args.Error(1)
}

func (m *MockRepository) UpdateOrganization(ctx context.Context, org *domain.Organization) error {
	args := m.Called(ctx, org)
	return args.Error(0)
}

// ErasePerson records the call with the erasable statuses as a slice, so a test can assert them.
func (m *MockRepository) ErasePerson(ctx context.Context, id string, erasable ...domain.PartyStatus) (domain.ErasureResult, error) {
	args := m.Called(ctx, id, erasable)
	if r, ok := args.Get(0).(domain.ErasureResult); ok {
		return r, args.Error(1)
	}
	return domain.ErasureResult{Found: true}, args.Error(1)
}

// IsErased answers false unless a test set an expectation: most tests are about a live party.
func (m *MockRepository) IsErased(ctx context.Context, id string) (bool, error) {
	for _, c := range m.ExpectedCalls {
		if c.Method == "IsErased" {
			args := m.Called(ctx, id)
			return args.Bool(0), args.Error(1)
		}
	}
	return false, nil
}

func (m *MockRepository) DeletedPartyIDs(ctx context.Context, after string, limit int) ([]string, error) {
	args := m.Called(ctx, after, limit)
	ids, _ := args.Get(0).([]string)
	return ids, args.Error(1)
}

func (m *MockRepository) SearchParties(ctx context.Context, criteria map[string]any) ([]domain.Party, error) {
	args := m.Called(ctx, criteria)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).([]domain.Party), args.Error(1)
}

type NoOpTransactionManager struct{}

func (m *NoOpTransactionManager) Run(ctx context.Context, fn func(context.Context) error) error {
	return fn(ctx)
}

// --- Tests ---

func TestHandleCreateParty_Individual(t *testing.T) {
	mockRepo := new(MockRepository)
	h := NewHandlers(mockRepo, nil, nil, &NoOpTransactionManager{})

	ctx := context.Background()
	mockRepo.On("CreateIndividual", ctx, testifymock.AnythingOfType("*domain.Individual")).Return(nil)
	mockRepo.On("GetIndividual", testifymock.Anything, testifymock.Anything).Return(nil, domain.ErrNotFound).Maybe()

	payload := map[string]any{
		"@type":      "Individual",
		"id":         "test-ind-1",
		"givenName":  "Test",
		"familyName": "User",
		"href":       "http://example.com/test-ind-1",
	}
	body, _ := json.Marshal(payload)

	delivery := amqp.Delivery{Body: body}
	err := h.HandleCreateParty(ctx, delivery)

	assert.NoError(t, err)
	mockRepo.AssertCalled(t, "CreateIndividual", ctx, testifymock.AnythingOfType("*domain.Individual"))
}

func TestHandleCreateParty_Organization(t *testing.T) {
	mockRepo := new(MockRepository)
	h := NewHandlers(mockRepo, nil, nil, &NoOpTransactionManager{})

	ctx := context.Background()
	mockRepo.On("CreateOrganization", ctx, testifymock.AnythingOfType("*domain.Organization")).Return(nil)
	mockRepo.On("GetOrganization", testifymock.Anything, testifymock.Anything).Return(nil, domain.ErrNotFound).Maybe()

	payload := map[string]any{
		"@type":         "Organization",
		"id":            "test-org-1",
		"tradingName":   "Test Corp",
		"isLegalEntity": true,
		"href":          "http://example.com/test-org-1",
	}
	body, _ := json.Marshal(payload)

	delivery := amqp.Delivery{Body: body}
	err := h.HandleCreateParty(ctx, delivery)

	assert.NoError(t, err)
	mockRepo.AssertCalled(t, "CreateOrganization", ctx, testifymock.AnythingOfType("*domain.Organization"))
}

func TestHandleDeleteParty(t *testing.T) {
	mockRepo := new(MockRepository)
	h := NewHandlers(mockRepo, nil, nil, &NoOpTransactionManager{})

	ctx := context.Background()

	// 1. GetParty is called first
	mockRepo.On("GetParty", ctx, "delete-test-1").Return(&domain.Party{
		ID:     "delete-test-1",
		Type:   domain.PartyTypeIndividual,
		Status: "Active",
	}, nil)

	// 2. GetIndividual is called (since type is Individual)
	mockRepo.On("GetIndividual", ctx, "delete-test-1").Return(&domain.Individual{
		Party: domain.Party{ID: "delete-test-1", Type: domain.PartyTypeIndividual, Status: "Active"},
	}, nil)

	// 3. UpdateIndividual is called with "DeletionPending"
	mockRepo.On("UpdateIndividual", ctx, testifymock.MatchedBy(func(ind *domain.Individual) bool {
		return ind.Status == "DeletionPending"
	})).Return(nil)

	payload := DeletePartyPayload{ID: "delete-test-1"}
	body, _ := json.Marshal(payload)

	delivery := amqp.Delivery{Body: body}
	err := h.HandleDeleteParty(ctx, delivery)

	assert.NoError(t, err)
	mockRepo.AssertCalled(t, "GetParty", ctx, "delete-test-1")
	mockRepo.AssertCalled(t, "GetIndividual", ctx, "delete-test-1")
	mockRepo.AssertCalled(t, "UpdateIndividual", ctx, testifymock.Anything)
}

func TestHandleSearchParty_ReturnsCompleteIndividualData(t *testing.T) {
	mockRepo := new(MockRepository)
	h := NewHandlers(mockRepo, nil, nil, &NoOpTransactionManager{})

	ctx := context.Background()

	// Mock SearchParties to return base Party objects
	baseParties := []domain.Party{
		{ID: "ind-1", Type: domain.PartyTypeIndividual, Status: "Active"},
		{ID: "ind-2", Type: domain.PartyTypeIndividual, Status: "Active"},
	}
	mockRepo.On("SearchParties", ctx, testifymock.Anything).Return(baseParties, nil)

	// Mock GetIndividual to return full Individual objects with givenName/familyName
	mockRepo.On("GetIndividual", ctx, "ind-1").Return(&domain.Individual{
		Party:      domain.Party{ID: "ind-1", Type: domain.PartyTypeIndividual, Status: "Active"},
		GivenName:  "John",
		FamilyName: "Doe",
	}, nil)
	mockRepo.On("GetIndividual", ctx, "ind-2").Return(&domain.Individual{
		Party:      domain.Party{ID: "ind-2", Type: domain.PartyTypeIndividual, Status: "Active"},
		GivenName:  "Jane",
		FamilyName: "Smith",
	}, nil)

	payload := SearchPartyPayload{}
	body, _ := json.Marshal(payload)

	delivery := amqp.Delivery{Body: body}
	err := h.HandleSearchParty(ctx, delivery)

	assert.NoError(t, err)
	// Verify that GetIndividual was called for each party to fetch full details
	mockRepo.AssertCalled(t, "GetIndividual", ctx, "ind-1")
	mockRepo.AssertCalled(t, "GetIndividual", ctx, "ind-2")
}

func TestHandleSearchParty_ReturnsCompleteOrganizationData(t *testing.T) {
	mockRepo := new(MockRepository)
	h := NewHandlers(mockRepo, nil, nil, &NoOpTransactionManager{})

	ctx := context.Background()

	// Mock SearchParties to return base Party objects
	baseParties := []domain.Party{
		{ID: "org-1", Type: domain.PartyTypeOrganization, Status: "Active"},
	}
	mockRepo.On("SearchParties", ctx, testifymock.Anything).Return(baseParties, nil)

	// Mock GetOrganization to return full Organization object with tradingName
	mockRepo.On("GetOrganization", ctx, "org-1").Return(&domain.Organization{
		Party:         domain.Party{ID: "org-1", Type: domain.PartyTypeOrganization, Status: "Active"},
		TradingName:   "Acme Corp",
		IsLegalEntity: true,
	}, nil)

	payload := SearchPartyPayload{}
	body, _ := json.Marshal(payload)

	delivery := amqp.Delivery{Body: body}
	err := h.HandleSearchParty(ctx, delivery)

	assert.NoError(t, err)
	// Verify that GetOrganization was called to fetch full details
	mockRepo.AssertCalled(t, "GetOrganization", ctx, "org-1")
}

func TestHandleSearchParty_MixedTypes(t *testing.T) {
	mockRepo := new(MockRepository)
	h := NewHandlers(mockRepo, nil, nil, &NoOpTransactionManager{})

	ctx := context.Background()

	// Mock SearchParties to return mixed party types
	baseParties := []domain.Party{
		{ID: "ind-1", Type: domain.PartyTypeIndividual, Status: "Active"},
		{ID: "org-1", Type: domain.PartyTypeOrganization, Status: "Active"},
	}
	mockRepo.On("SearchParties", ctx, testifymock.Anything).Return(baseParties, nil)

	// Mock GetIndividual and GetOrganization
	mockRepo.On("GetIndividual", ctx, "ind-1").Return(&domain.Individual{
		Party:      domain.Party{ID: "ind-1", Type: domain.PartyTypeIndividual, Status: "Active"},
		GivenName:  "John",
		FamilyName: "Doe",
	}, nil)
	mockRepo.On("GetOrganization", ctx, "org-1").Return(&domain.Organization{
		Party:         domain.Party{ID: "org-1", Type: domain.PartyTypeOrganization, Status: "Active"},
		TradingName:   "Acme Corp",
		IsLegalEntity: true,
	}, nil)

	payload := SearchPartyPayload{}
	body, _ := json.Marshal(payload)

	delivery := amqp.Delivery{Body: body}
	err := h.HandleSearchParty(ctx, delivery)

	assert.NoError(t, err)
	mockRepo.AssertCalled(t, "GetIndividual", ctx, "ind-1")
	mockRepo.AssertCalled(t, "GetOrganization", ctx, "org-1")
}
