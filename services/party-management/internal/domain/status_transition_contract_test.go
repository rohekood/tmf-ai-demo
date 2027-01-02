package domain

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// statusesFor must agree with the self-service UI's PARTY_STATUSES; both read
// testdata/party-status/statuses.json.
func TestStatusesFor_MatchesPartyStatusContract(t *testing.T) {
	raw, err := os.ReadFile("../../../../testdata/party-status/statuses.json")
	require.NoError(t, err)
	var contract struct {
		Statuses []struct {
			Status string   `json:"status"`
			Types  []string `json:"types"`
		} `json:"statuses"`
	}
	require.NoError(t, json.Unmarshal(raw, &contract))
	require.NotEmpty(t, contract.Statuses)

	for _, typ := range []PartyType{PartyTypeIndividual, PartyTypeOrganization} {
		var want []string
		for _, s := range contract.Statuses {
			for _, ty := range s.Types {
				if ty == string(typ) {
					want = append(want, s.Status)
				}
			}
		}
		var got []string
		for _, s := range statusesFor(typ) {
			got = append(got, string(s))
		}
		assert.ElementsMatch(t, want, got, string(typ))
	}
}
