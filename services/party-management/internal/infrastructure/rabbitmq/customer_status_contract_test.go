package rabbitmq

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The pre-check must agree with customer-management's saga on which customer statuses block a
// party deletion; both read testdata/customer-status/statuses.json.
func TestCustomerCheckerRPC_HasCustomers_MatchesCustomerStatusContract(t *testing.T) {
	raw, err := os.ReadFile("../../../../../testdata/customer-status/statuses.json")
	require.NoError(t, err)
	var contract struct {
		Statuses []struct {
			Status              string `json:"status"`
			BlocksPartyDeletion bool   `json:"blocksPartyDeletion"`
		} `json:"statuses"`
		UnlistedBlocks bool `json:"unlistedStatusBlocksPartyDeletion"`
	}
	require.NoError(t, json.Unmarshal(raw, &contract))
	require.NotEmpty(t, contract.Statuses)

	check := func(t *testing.T, status string, want bool) {
		body, err := json.Marshal([]map[string]string{{"status": status}})
		require.NoError(t, err)
		checker := &CustomerCheckerRPC{rpcClient: &mockRPCRequester{response: body}}
		has, err := checker.HasCustomers(context.Background(), "p1")
		require.NoError(t, err)
		assert.Equal(t, want, has)
	}
	for _, s := range contract.Statuses {
		t.Run(s.Status, func(t *testing.T) { check(t, s.Status, s.BlocksPartyDeletion) })
	}
	t.Run("unlisted", func(t *testing.T) { check(t, "NotAStatus", contract.UnlistedBlocks) })
}
