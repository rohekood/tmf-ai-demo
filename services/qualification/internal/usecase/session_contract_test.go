package usecase

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"tmf/services/qualification/internal/core/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// invalidAddressSessionFixture is the body query.qual.session.get replies with for an address GIS
// reports as INVALID_ADDRESS. The BFF forwards it unchanged and the UI (QualifyPage) shows the
// constraint text, so the fixture is shared with the BFF and UI tests
// (services/self-service/docs/contracts): a change to the wording or the shape must change all three.
const invalidAddressSessionFixture = "../../../self-service/docs/contracts/qualification-session-invalid-address.json"

// The session stored for an INVALID_ADDRESS check marshals to the shared fixture's status and
// offers, with the constraint text as literal wire text (not the Go constant, which a rewording
// would change along with this test).
func TestCheckEligibility_InvalidAddressSessionMatchesSharedFixture(t *testing.T) {
	raw, err := os.ReadFile(invalidAddressSessionFixture)
	require.NoError(t, err)
	var want struct {
		ID, CustomerID  string
		Address         domain.Address
		Status          string
		QualifiedOffers json.RawMessage
	}
	require.NoError(t, json.Unmarshal(raw, &want))

	f := newFixture(nil)
	f.gis.On("CheckPolygon", mock.Anything, mock.Anything).Return(domain.GISResult{Reason: "INVALID_ADDRESS"}, nil)
	f.inv.On("GetPortCapacity", mock.Anything, mock.Anything).Return(10, nil)
	f.cat.On("GetOffersByCategory", mock.Anything, mock.Anything).Return([]domain.EligibleCategory{{ID: "offer-1", Name: "Fiber 100"}}, nil)
	require.NoError(t, f.uc.Execute(context.Background(), domain.CheckEligibilityCommand{
		SessionID: want.ID, CustomerID: want.CustomerID, Address: want.Address,
	}))

	require.Len(t, f.store.sessions, 1)
	wire, err := json.Marshal(f.store.sessions[0])
	require.NoError(t, err)
	var got struct {
		ID              string
		Status          string
		QualifiedOffers json.RawMessage
	}
	require.NoError(t, json.Unmarshal(wire, &got))

	assert.Equal(t, want.ID, got.ID)
	assert.Equal(t, want.Status, got.Status)
	assert.JSONEq(t, string(want.QualifiedOffers), string(got.QualifiedOffers))
	assert.Contains(t, string(got.QualifiedOffers), `"constraints":["Address not recognised: check street, number, zip and city"]`)
}
