package usecase

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/core/ports"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type fixture struct {
	gis   *MockGISClient
	inv   *MockInventoryClient
	cat   *MockCatalogClient
	store *fakeStore
	uc    *CheckEligibility
}

func newFixture(catPricing ports.CatalogPricingClient) *fixture {
	f := &fixture{
		gis:   new(MockGISClient),
		inv:   new(MockInventoryClient),
		cat:   new(MockCatalogClient),
		store: &fakeStore{},
	}
	if catPricing == nil {
		catPricing = &MockCatalogPricingClient{}
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	f.uc = NewCheckEligibility(f.gis, f.inv, f.cat, f.store, f.store, f.store, catPricing, logger)
	return f
}

func TestCheckEligibilityUseCase_Check(t *testing.T) {
	cmd := domain.CheckEligibilityCommand{
		CorrelationID:  "test-correlation-id",
		Address:        domain.Address{Street: "Main St", Number: "123", City: "Tech City"},
		CategoryFilter: []string{"Fiber"},
	}
	offers := []domain.EligibleCategory{{ID: "offer-1", Name: "Fiber 100"}}

	t.Run("Qualified: session and outbox event saved together", func(t *testing.T) {
		f := newFixture(nil)
		f.gis.On("CheckPolygon", mock.Anything, cmd.Address).Return(domain.GISResult{InFootprint: true}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, cmd.Address).Return(5, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, "Fiber").Return(offers, nil)

		require.NoError(t, f.uc.Execute(context.Background(), cmd))

		r := f.store.result(t)
		assert.Equal(t, domain.StatusQualified, r.Status)
		assert.Equal(t, cmd.CorrelationID, r.CorrelationID)
		assert.NotEmpty(t, r.QualificationID)
		assert.Len(t, r.EligibleCategories, 1)

		require.Len(t, f.store.sessions, 1)
		assert.Equal(t, f.store.sessions[0].ID, r.SessionID, "event references the saved session")
		assert.NotEmpty(t, r.SessionID)
		assert.JSONEq(t, `{"X-Correlation-ID":"test-correlation-id"}`, string(f.store.events[0].Headers))
	})

	t.Run("Street and house number (personal data) are never logged", func(t *testing.T) {
		var buf bytes.Buffer
		f := newFixture(nil)
		f.uc.logger = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
		c := cmd
		c.Address = domain.Address{Street: "Confidential Allee", Number: "7741", City: "Tech City"}
		f.gis.On("CheckPolygon", mock.Anything, c.Address).Return(domain.GISResult{InFootprint: true}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, c.Address).Return(5, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, "Fiber").Return(offers, nil)

		require.NoError(t, f.uc.Execute(context.Background(), c))

		assert.NotEmpty(t, buf.String())
		assert.NotContains(t, buf.String(), "Confidential")
		assert.NotContains(t, buf.String(), "7741")
	})

	t.Run("Pre-generated session id is kept", func(t *testing.T) {
		f := newFixture(nil)
		f.gis.On("CheckPolygon", mock.Anything, cmd.Address).Return(domain.GISResult{InFootprint: true}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, cmd.Address).Return(5, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, "Fiber").Return(offers, nil)

		c := cmd
		c.SessionID = "sess-123"
		require.NoError(t, f.uc.Execute(context.Background(), c))

		assert.Equal(t, "sess-123", f.store.result(t).SessionID)
		assert.Equal(t, "sess-123", f.store.sessions[0].ID)
	})

	t.Run("Missing session id is derived deterministically from the correlation id", func(t *testing.T) {
		run := func(corr string) *fixture {
			f := newFixture(nil)
			f.gis.On("CheckPolygon", mock.Anything, cmd.Address).Return(domain.GISResult{InFootprint: true}, nil)
			f.inv.On("GetPortCapacity", mock.Anything, cmd.Address).Return(5, nil)
			f.cat.On("GetOffersByCategory", mock.Anything, "Fiber").Return(offers, nil)
			c := cmd
			c.CorrelationID = corr
			require.NoError(t, f.uc.Execute(context.Background(), c))
			return f
		}
		a, b, other := run("corr-A"), run("corr-A"), run("corr-B")
		assert.Equal(t, a.store.sessions[0].ID, b.store.sessions[0].ID, "redelivery maps to the same session")
		assert.NotEqual(t, a.store.sessions[0].ID, other.store.sessions[0].ID)

		n1, n2 := run(""), run("")
		assert.NotEqual(t, n1.store.sessions[0].ID, n2.store.sessions[0].ID, "no correlation id: nothing to derive from")
	})

	t.Run("Neither session id nor correlation id logs a duplicate-on-redelivery warning", func(t *testing.T) {
		run := func(corr string) string {
			var buf bytes.Buffer
			f := newFixture(nil)
			f.uc.logger = slog.New(slog.NewTextHandler(&buf, nil))
			f.gis.On("CheckPolygon", mock.Anything, cmd.Address).Return(domain.GISResult{InFootprint: true}, nil)
			f.inv.On("GetPortCapacity", mock.Anything, cmd.Address).Return(5, nil)
			f.cat.On("GetOffersByCategory", mock.Anything, "Fiber").Return(offers, nil)
			c := cmd
			c.CorrelationID = corr
			require.NoError(t, f.uc.Execute(context.Background(), c))
			return buf.String()
		}
		assert.Contains(t, run(""), "neither sessionId nor correlationId")
		assert.NotContains(t, run("corr-A"), "neither sessionId nor correlationId")
	})

	t.Run("Session conflict is permanent (dead-lettered, not retried)", func(t *testing.T) {
		f := newFixture(nil)
		f.store.err = domain.ErrSessionConflict
		f.gis.On("CheckPolygon", mock.Anything, cmd.Address).Return(domain.GISResult{InFootprint: true}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, cmd.Address).Return(5, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, "Fiber").Return(offers, nil)

		err := f.uc.Execute(context.Background(), cmd)
		require.Error(t, err)
		assert.True(t, rabbitmq.IsPermanent(err))
		assert.ErrorIs(t, err, domain.ErrSessionConflict)
	})

	t.Run("Other persistence errors stay retryable", func(t *testing.T) {
		f := newFixture(nil)
		f.store.err = errors.New("db down")
		f.gis.On("CheckPolygon", mock.Anything, cmd.Address).Return(domain.GISResult{InFootprint: true}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, cmd.Address).Return(5, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, "Fiber").Return(offers, nil)

		assert.False(t, rabbitmq.IsPermanent(f.uc.Execute(context.Background(), cmd)))
	})

	t.Run("A command of an erased customer is acknowledged and stores neither the session nor its event", func(t *testing.T) {
		f := newFixture(nil)
		f.store.erased = true
		authCmd := cmd
		authCmd.CustomerID = "cust-1"
		f.gis.On("CheckPolygon", mock.Anything, authCmd.Address).Return(domain.GISResult{InFootprint: true}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, authCmd.Address).Return(5, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, "Fiber").Return(offers, nil)

		require.NoError(t, f.uc.Execute(context.Background(), authCmd))

		assert.Empty(t, f.store.sessions)
		assert.Empty(t, f.store.events)
	})

	t.Run("Anonymous caller gets generic-priced offers", func(t *testing.T) {
		f := newFixture(nil)
		f.gis.On("CheckPolygon", mock.Anything, cmd.Address).Return(domain.GISResult{InFootprint: true}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, cmd.Address).Return(5, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, "Fiber").Return(offers, nil)

		require.NoError(t, f.uc.Execute(context.Background(), cmd))

		r := f.store.result(t)
		require.Len(t, r.QualifiedOffers, 1)
		assert.Equal(t, domain.PriceTypeGeneric, r.QualifiedOffers[0].PriceType)
		assert.Equal(t, 100.0, r.QualifiedOffers[0].Price.Amount)
	})

	t.Run("Authenticated caller gets the catalog price too: tier discounts belong to services/pricing", func(t *testing.T) {
		f := newFixture(nil)
		authCmd := cmd
		authCmd.CustomerID = "cust-1"
		f.gis.On("CheckPolygon", mock.Anything, authCmd.Address).Return(domain.GISResult{InFootprint: true}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, authCmd.Address).Return(5, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, "Fiber").Return(offers, nil)

		require.NoError(t, f.uc.Execute(context.Background(), authCmd))

		r := f.store.result(t)
		require.Len(t, r.QualifiedOffers, 1)
		assert.Equal(t, domain.PriceTypeGeneric, r.QualifiedOffers[0].PriceType)
		assert.Equal(t, 100.0, r.QualifiedOffers[0].Price.Amount)
	})

	t.Run("Unqualified: no capacity", func(t *testing.T) {
		f := newFixture(nil)
		f.gis.On("CheckPolygon", mock.Anything, cmd.Address).Return(domain.GISResult{InFootprint: true}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, cmd.Address).Return(0, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, "Fiber").Return(offers, nil)

		require.NoError(t, f.uc.Execute(context.Background(), cmd))

		r := f.store.result(t)
		assert.Equal(t, domain.StatusUnqualified, r.Status)
		assert.Equal(t, "No network capacity available", r.UnavailabilityReason)
		require.Len(t, f.store.sessions, 1)

		// The catalog offers are returned as NOT_AVAILABLE with a reason instead of dropped,
		// both in the event result and in the persisted session the BFF reads.
		for _, offers := range [][]domain.QualifiedOffer{r.QualifiedOffers, f.store.sessions[0].QualifiedOffers} {
			require.Len(t, offers, 1)
			assert.Equal(t, "offer-1", offers[0].OfferingID)
			assert.Equal(t, domain.EligibilityNotAvailable, offers[0].Eligibility)
			assert.Equal(t, []string{"No free ports at this address"}, offers[0].Constraints)
			assert.Equal(t, 100.0, offers[0].Price.Amount, "price is still shown")
		}
	})

	t.Run("Unqualified: address outside service area", func(t *testing.T) {
		f := newFixture(nil)
		f.gis.On("CheckPolygon", mock.Anything, mock.Anything).Return(domain.GISResult{}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, mock.Anything).Return(10, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, mock.Anything).Return(offers, nil)

		require.NoError(t, f.uc.Execute(context.Background(), domain.CheckEligibilityCommand{Address: domain.Address{City: "Nowhere"}, CustomerID: "cust-1"}))

		r := f.store.result(t)
		assert.Equal(t, domain.StatusUnqualified, r.Status)
		assert.Equal(t, "Address outside service area", r.UnavailabilityReason)
		require.Len(t, r.QualifiedOffers, 1)
		assert.Equal(t, domain.EligibilityNotAvailable, r.QualifiedOffers[0].Eligibility)
		assert.Equal(t, []string{"Address outside service area"}, r.QualifiedOffers[0].Constraints)
		assert.Equal(t, domain.PriceTypeGeneric, r.QualifiedOffers[0].PriceType)
	})

	t.Run("Unqualified: GIS says INVALID_ADDRESS, distinct constraint and reason", func(t *testing.T) {
		f := newFixture(nil)
		f.gis.On("CheckPolygon", mock.Anything, mock.Anything).Return(domain.GISResult{Reason: "INVALID_ADDRESS"}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, mock.Anything).Return(10, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, mock.Anything).Return(offers, nil)

		require.NoError(t, f.uc.Execute(context.Background(), domain.CheckEligibilityCommand{Address: domain.Address{City: "Berlin"}, CustomerID: "cust-1"}))

		r := f.store.result(t)
		assert.Equal(t, domain.StatusUnqualified, r.Status)
		assert.Equal(t, domain.ConstraintInvalidAddress, r.UnavailabilityReason)
		require.Len(t, r.QualifiedOffers, 1)
		assert.Equal(t, domain.EligibilityNotAvailable, r.QualifiedOffers[0].Eligibility)
		assert.Equal(t, []string{domain.ConstraintInvalidAddress}, r.QualifiedOffers[0].Constraints)
	})

	t.Run("Unqualified: GIS says OUT_OF_FOOTPRINT or an unknown reason, outside service area", func(t *testing.T) {
		for _, reason := range []string{"OUT_OF_FOOTPRINT", "SOMETHING_NEW"} {
			f := newFixture(nil)
			f.gis.On("CheckPolygon", mock.Anything, mock.Anything).Return(domain.GISResult{Reason: reason}, nil)
			f.inv.On("GetPortCapacity", mock.Anything, mock.Anything).Return(10, nil)
			f.cat.On("GetOffersByCategory", mock.Anything, mock.Anything).Return(offers, nil)

			require.NoError(t, f.uc.Execute(context.Background(), domain.CheckEligibilityCommand{Address: domain.Address{City: "Nowhere"}}))

			r := f.store.result(t)
			assert.Equal(t, "Address outside service area", r.UnavailabilityReason, reason)
			assert.Equal(t, []string{"Address outside service area"}, r.QualifiedOffers[0].Constraints, reason)
		}
	})

	t.Run("Unqualified with an empty catalog: no offers, session-level reason only", func(t *testing.T) {
		f := newFixture(nil)
		f.gis.On("CheckPolygon", mock.Anything, mock.Anything).Return(domain.GISResult{}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, mock.Anything).Return(10, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, mock.Anything).Return([]domain.EligibleCategory{}, nil)

		require.NoError(t, f.uc.Execute(context.Background(), domain.CheckEligibilityCommand{Address: domain.Address{City: "Nowhere"}}))

		r := f.store.result(t)
		assert.Equal(t, domain.StatusUnqualified, r.Status)
		assert.Equal(t, "Address outside service area", r.UnavailabilityReason)
		assert.Empty(t, r.QualifiedOffers)
	})

	t.Run("Unqualified and pricing fails: both reasons, zero price", func(t *testing.T) {
		f := newFixture(&mockCatPricingErr{})
		f.gis.On("CheckPolygon", mock.Anything, mock.Anything).Return(domain.GISResult{}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, mock.Anything).Return(10, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, mock.Anything).Return([]domain.EligibleCategory{{ID: "off-err", Name: "Offer Err"}}, nil)

		require.NoError(t, f.uc.Execute(context.Background(), domain.CheckEligibilityCommand{Address: domain.Address{City: "Nowhere"}}))

		r := f.store.result(t)
		require.Len(t, r.QualifiedOffers, 1)
		assert.Equal(t, []string{"Address outside service area", "Pricing unavailable"}, r.QualifiedOffers[0].Constraints)
		assert.Equal(t, domain.Price{}, r.QualifiedOffers[0].Price)
	})

	t.Run("Qualified address but every offer fails pricing: session is Unqualified", func(t *testing.T) {
		f := newFixture(&mockCatPricingErr{})
		f.gis.On("CheckPolygon", mock.Anything, mock.Anything).Return(domain.GISResult{InFootprint: true}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, mock.Anything).Return(10, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, mock.Anything).Return([]domain.EligibleCategory{
			{ID: "off-err", Name: "Offer Err"},
			{ID: "off-err", Name: "Offer Err Twin"},
		}, nil)

		require.NoError(t, f.uc.Execute(context.Background(), domain.CheckEligibilityCommand{Address: domain.Address{City: "Berlin"}, CustomerID: "cust-1"}))

		r := f.store.result(t)
		assert.Equal(t, domain.StatusUnqualified, r.Status)
		assert.Equal(t, string(domain.StatusUnqualified), f.store.sessions[0].Status)
		assert.Equal(t, "No offering could be ordered at this address", r.UnavailabilityReason)
		assert.Empty(t, r.EligibleCategories)
		require.Len(t, r.QualifiedOffers, 2)
		for _, o := range r.QualifiedOffers {
			assert.Equal(t, domain.EligibilityNotAvailable, o.Eligibility)
			assert.Equal(t, []string{"Pricing unavailable"}, o.Constraints)
		}
	})

	t.Run("Qualified address with an empty catalog: session is Unqualified", func(t *testing.T) {
		f := newFixture(nil)
		f.gis.On("CheckPolygon", mock.Anything, mock.Anything).Return(domain.GISResult{InFootprint: true}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, mock.Anything).Return(10, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, mock.Anything).Return([]domain.EligibleCategory{}, nil)

		require.NoError(t, f.uc.Execute(context.Background(), domain.CheckEligibilityCommand{Address: domain.Address{City: "Berlin"}}))

		r := f.store.result(t)
		assert.Equal(t, domain.StatusUnqualified, r.Status)
		assert.Equal(t, "No offering could be ordered at this address", r.UnavailabilityReason)
	})

	t.Run("Dependency failure with session id: ERROR session and event saved together", func(t *testing.T) {
		f := newFixture(nil)
		f.gis.On("CheckPolygon", mock.Anything, cmd.Address).Return(domain.GISResult{}, errors.New("GIS service down"))
		f.inv.On("GetPortCapacity", mock.Anything, cmd.Address).Return(5, nil).Maybe()
		f.cat.On("GetOffersByCategory", mock.Anything, "Fiber").Return(offers, nil).Maybe()

		c := cmd
		c.SessionID = "sess-err"
		c.CustomerID = "cust-1"
		require.NoError(t, f.uc.Execute(context.Background(), c))

		r := f.store.result(t)
		assert.Equal(t, domain.StatusError, r.Status)
		assert.Equal(t, "sess-err", r.SessionID)
		assert.Contains(t, r.UnavailabilityReason, "GIS service down")
		require.Len(t, f.store.sessions, 1)
		assert.Equal(t, "sess-err", f.store.sessions[0].ID)
		assert.Equal(t, string(domain.StatusError), f.store.sessions[0].Status)
	})

	t.Run("Dependency failure without session id: only the event is saved", func(t *testing.T) {
		f := newFixture(nil)
		f.gis.On("CheckPolygon", mock.Anything, cmd.Address).Return(domain.GISResult{}, errors.New("GIS service down"))
		f.inv.On("GetPortCapacity", mock.Anything, cmd.Address).Return(5, nil).Maybe()
		f.cat.On("GetOffersByCategory", mock.Anything, "Fiber").Return(offers, nil).Maybe()

		require.NoError(t, f.uc.Execute(context.Background(), cmd))

		r := f.store.result(t)
		assert.Equal(t, domain.StatusError, r.Status)
		assert.Empty(t, r.SessionID)
		assert.Empty(t, f.store.sessions)
	})

	t.Run("Failure-path save error is returned, not discarded", func(t *testing.T) {
		f := newFixture(nil)
		f.store.err = errors.New("db down")
		f.gis.On("CheckPolygon", mock.Anything, cmd.Address).Return(domain.GISResult{}, errors.New("GIS service down"))
		f.inv.On("GetPortCapacity", mock.Anything, cmd.Address).Return(5, nil).Maybe()
		f.cat.On("GetOffersByCategory", mock.Anything, "Fiber").Return(offers, nil).Maybe()

		c := cmd
		c.SessionID = "sess-err"
		err := f.uc.Execute(context.Background(), c)

		require.Error(t, err)
		assert.ErrorContains(t, err, "db down")
		assert.Empty(t, f.store.events, "no event without the session")
		assert.Empty(t, f.store.sessions)
	})

	t.Run("A failing outbox write rolls the session back with it", func(t *testing.T) {
		f := newFixture(nil)
		f.store.addErr = errors.New("outbox down")
		f.gis.On("CheckPolygon", mock.Anything, mock.Anything).Return(domain.GISResult{InFootprint: true}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, mock.Anything).Return(10, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, mock.Anything).Return(offers, nil).Maybe()

		err := f.uc.Execute(context.Background(), cmd)

		require.Error(t, err)
		assert.ErrorContains(t, err, "outbox down")
		assert.Equal(t, 1, f.store.runs, "session and event are written in one transaction")
		assert.Empty(t, f.store.sessions, "the session is not committed without its event")
		assert.Empty(t, f.store.events)
	})

	t.Run("A redelivery whose session already exists writes nothing more", func(t *testing.T) {
		f := newFixture(nil)
		f.store.exists = true
		f.gis.On("CheckPolygon", mock.Anything, mock.Anything).Return(domain.GISResult{InFootprint: true}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, mock.Anything).Return(10, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, mock.Anything).Return(offers, nil).Maybe()

		require.NoError(t, f.uc.Execute(context.Background(), cmd))
		assert.Empty(t, f.store.sessions)
		assert.Empty(t, f.store.events, "the earlier commit already stored the event")
	})

	t.Run("Catalog error is reported as an Error result", func(t *testing.T) {
		f := newFixture(nil)
		f.gis.On("CheckPolygon", mock.Anything, mock.Anything).Return(domain.GISResult{InFootprint: true}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, mock.Anything).Return(10, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, "Internet").Return(nil, errors.New("catalog err"))

		err := f.uc.Execute(context.Background(), domain.CheckEligibilityCommand{
			Address:        domain.Address{City: "Berlin"},
			CategoryFilter: []string{"Internet"},
		})
		require.NoError(t, err)
		assert.Equal(t, domain.StatusError, f.store.result(t).Status)
	})

	t.Run("Inventory error is reported as an Error result", func(t *testing.T) {
		f := newFixture(nil)
		f.gis.On("CheckPolygon", mock.Anything, mock.Anything).Return(domain.GISResult{InFootprint: true}, nil).Maybe()
		f.inv.On("GetPortCapacity", mock.Anything, mock.Anything).Return(0, errors.New("inv err"))
		f.cat.On("GetOffersByCategory", mock.Anything, mock.Anything).Return(offers, nil).Maybe()

		require.NoError(t, f.uc.Execute(context.Background(), cmd))
		assert.Equal(t, domain.StatusError, f.store.result(t).Status)
	})

	t.Run("Pricing error marks the offer NOT_AVAILABLE; success path save error fails the command atomically", func(t *testing.T) {
		f := newFixture(&mockCatPricingErr{})
		f.gis.On("CheckPolygon", mock.Anything, mock.Anything).Return(domain.GISResult{InFootprint: true}, nil)
		f.inv.On("GetPortCapacity", mock.Anything, mock.Anything).Return(10, nil)
		f.cat.On("GetOffersByCategory", mock.Anything, mock.Anything).Return([]domain.EligibleCategory{
			{ID: "off-1", Name: "Offer 1"},
			{ID: "off-err", Name: "Offer Err"},
		}, nil)

		c := domain.CheckEligibilityCommand{Address: domain.Address{City: "Berlin"}, CustomerID: "cust-1"}
		require.NoError(t, f.uc.Execute(context.Background(), c))
		got := f.store.result(t).QualifiedOffers
		require.Len(t, got, 2)
		assert.Equal(t, domain.EligibilityQualified, got[0].Eligibility)
		assert.Empty(t, got[0].Constraints)
		assert.Equal(t, "off-err", got[1].OfferingID)
		assert.Equal(t, domain.EligibilityNotAvailable, got[1].Eligibility)
		assert.Equal(t, []string{"Pricing unavailable"}, got[1].Constraints)
		assert.Equal(t, domain.Price{}, got[1].Price)
		assert.Equal(t, domain.StatusQualified, f.store.result(t).Status, "session stays Qualified while other offers are available")

		f.store.err = errors.New("session err")
		f.store.events, f.store.sessions = nil, nil
		err := f.uc.Execute(context.Background(), c)
		require.Error(t, err)
		assert.ErrorContains(t, err, "session err")
		assert.Empty(t, f.store.events)
		assert.Empty(t, f.store.sessions)
	})

	t.Run("Saving survives an already-cancelled request context", func(t *testing.T) {
		f := newFixture(nil)
		f.gis.On("CheckPolygon", mock.Anything, mock.Anything).Return(domain.GISResult{}, nil).Maybe()
		f.inv.On("GetPortCapacity", mock.Anything, mock.Anything).Return(1, nil).Maybe()
		f.cat.On("GetOffersByCategory", mock.Anything, mock.Anything).Return(offers, nil).Maybe()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		require.NoError(t, f.uc.Execute(ctx, cmd))
		assert.NoError(t, f.store.ctxErr)
	})
}

func TestOutboxHeaders(t *testing.T) {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUser, "alice")
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderAuthorization), "Bearer secret-token")

	got := string(outboxHeaders(ctx, "corr-1"))
	assert.JSONEq(t, `{"X-Correlation-ID":"corr-1","user":"alice"}`, got)
	assert.NotContains(t, got, "secret-token")
	assert.NotContains(t, got, "Authorization")

	assert.JSONEq(t, `{}`, string(outboxHeaders(context.Background(), "")))

	// A customer's id is stored in canonical form, so the erase finds the row by an exact match.
	upper := "0F8FAD5B-D9CB-469F-A165-70867728950E"
	lower := "0f8fad5b-d9cb-469f-a165-70867728950e"
	cctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUser, upper)
	cctx = context.WithValue(cctx, rabbitmq.ContextKeyUserID, "{"+upper+"}")
	assert.JSONEq(t, `{"user":"`+lower+`","X-User-ID":"`+lower+`"}`, string(outboxHeaders(cctx, "")))

	// X-User-ID (ContextKeyUserID) is persisted so the relayed event reaches the user's /ws/events.
	uctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "u-42")
	assert.JSONEq(t, `{"X-Correlation-ID":"corr-2","X-User-ID":"u-42"}`, string(outboxHeaders(uctx, "corr-2")))
}

type mockCatPricingErr struct {
	MockCatalogPricingClient
}

func (m *mockCatPricingErr) GetOffering(ctx context.Context, offeringID string) (*ports.Offering, error) {
	if offeringID == "off-err" {
		return nil, errors.New("pricing err")
	}
	return &ports.Offering{ID: offeringID, Name: "Offer 1", BasePrice: 10.0, Currency: "EUR"}, nil
}
