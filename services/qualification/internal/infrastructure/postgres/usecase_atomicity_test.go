package postgres_test

import (
	"context"
	"errors"
	"testing"

	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/core/ports"
	"tmf/services/qualification/internal/infrastructure/postgres"
	"tmf/services/qualification/internal/usecase"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeGIS struct{}

func (fakeGIS) CheckPolygon(context.Context, domain.Address) (bool, error) { return true, nil }

type fakeInventory struct{}

func (fakeInventory) GetPortCapacity(context.Context, domain.Address) (int, error) { return 5, nil }

type fakeCatalog struct{}

func (fakeCatalog) GetOffersByCategory(context.Context, string) ([]domain.EligibleCategory, error) {
	return []domain.EligibleCategory{{ID: "off-1", Name: "Fiber 100"}}, nil
}

type fakePricing struct{}

func (fakePricing) GetOffering(_ context.Context, id string) (*ports.Offering, error) {
	return &ports.Offering{ID: id, Name: "Fiber 100", BasePrice: 10, Currency: "EUR"}, nil
}

type fakeCustomers struct{}

func (fakeCustomers) GetCustomer(context.Context, string) (*ports.Customer, error) {
	return &ports.Customer{Tier: "Standard", Segment: "Residential", Status: "Active"}, nil
}

// failingOutbox fails the outbox insert, the last write of the unit of work.
type failingOutbox struct{ err error }

func (f failingOutbox) Add(context.Context, domain.OutboxEvent) error { return f.err }

// GAP-017: CheckEligibility opens the transaction itself (TransactionManager.Run) and writes the
// session and its outbox event inside it, so an outbox insert that fails leaves no session
// behind, against real Postgres. A passing control run proves the same wiring commits both.
func TestCheckEligibilityIsAtomicOnPostgres(t *testing.T) {
	db, _ := startPG(t)
	tm := postgres.NewTxManager(db)
	sessions := postgres.NewSessionRepository(db)
	newUC := func(outbox ports.OutboxRepository) *usecase.CheckEligibility {
		return usecase.NewCheckEligibility(fakeGIS{}, fakeInventory{}, fakeCatalog{}, sessions, outbox, tm,
			fakeCustomers{}, fakePricing{}, quietLogger())
	}
	cmd := domain.CheckEligibilityCommand{
		SessionID:     uuid.New().String(),
		CorrelationID: "corr-atomic",
		Address:       domain.Address{Street: "Main St", Number: "1"},
	}

	t.Run("a failing outbox insert leaves no session", func(t *testing.T) {
		boom := errors.New("outbox insert failed")
		err := newUC(failingOutbox{err: boom}).Execute(context.Background(), cmd)
		require.ErrorIs(t, err, boom)
		assert.Zero(t, count(t, db, `SELECT count(*) FROM qualification_sessions`), "session rolled back")
		assert.Zero(t, count(t, db, `SELECT count(*) FROM outbox_events`))
	})

	t.Run("control: the real outbox commits session and event together", func(t *testing.T) {
		require.NoError(t, newUC(postgres.NewOutboxRepository(db)).Execute(context.Background(), cmd))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM qualification_sessions WHERE id = $1`, cmd.SessionID))
		assert.Equal(t, 1, count(t, db, `SELECT count(*) FROM outbox_events WHERE routing_key = $1`, domain.RoutingKeyEligibilityChecked))
	})
}
