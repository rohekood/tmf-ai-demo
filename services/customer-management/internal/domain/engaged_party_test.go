package domain

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidPartyType(t *testing.T) {
	assert.True(t, ValidPartyType("Individual"))
	assert.True(t, ValidPartyType("Organization"))
	for _, bad := range []string{"", "individual", "Person", "Organisation"} {
		assert.False(t, ValidPartyType(bad), bad)
	}
}

func TestCustomerEngagedParty(t *testing.T) {
	assert.Nil(t, Customer{}.EngagedParty())
	assert.Equal(t, &EngagedParty{ID: "p1", ReferredType: "Organization"},
		Customer{PartyID: "p1", PartyType: "Organization"}.EngagedParty())
}

func TestCustomerMarshalJSON_EngagedParty(t *testing.T) {
	raw, err := json.Marshal(&Customer{ID: "c1", PartyID: "p1", PartyType: "Individual"})
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	assert.Equal(t, map[string]any{"id": "p1", "@referredType": "Individual"}, m["engagedParty"])
	// the flat fields stay for existing consumers
	assert.Equal(t, "p1", m["partyId"])
	assert.Equal(t, "Individual", m["partyType"])

	// round trip: the extra key is ignored on decode
	var back Customer
	require.NoError(t, json.Unmarshal(raw, &back))
	assert.Equal(t, "p1", back.PartyID)
	assert.Equal(t, "Individual", back.PartyType)
}

func TestCustomerMarshalJSON_NoParty(t *testing.T) {
	raw, err := json.Marshal(Customer{ID: "c1"})
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "engagedParty")
}

func TestCustomerMarshalJSON_UntypedParty(t *testing.T) {
	raw, err := json.Marshal(Customer{ID: "c1", PartyID: "p1"})
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"engagedParty":{"id":"p1"}`)
}
