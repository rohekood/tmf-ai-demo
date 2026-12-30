package rabbitmq

import (
	"context"
	"errors"
	"testing"

	"tmf/services/customer-management/internal/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockRPCRequester struct {
	response []byte
	err      error
}

func (m *mockRPCRequester) RequestToExchange(_ context.Context, _, _ string, _ any) ([]byte, error) {
	return m.response, m.err
}

func TestPartyCheckerRPC_CheckParty_Active(t *testing.T) {
	checker := &PartyCheckerRPC{
		rpcClient: &mockRPCRequester{response: []byte(`{"id":"p1","@type":"Organization","status":"Active"}`)},
	}
	partyType, err := checker.CheckParty(context.Background(), "p1")
	assert.NoError(t, err)
	assert.Equal(t, "Organization", partyType)
}

func TestPartyCheckerRPC_CheckParty_Deleted(t *testing.T) {
	checker := &PartyCheckerRPC{
		rpcClient: &mockRPCRequester{response: []byte(`{"id":"p1","status":"Deleted"}`)},
	}
	_, err := checker.CheckParty(context.Background(), "p1")
	assert.Error(t, err)
	assert.ErrorIs(t, err, domain.ErrPartyDeleted)
}

func TestPartyCheckerRPC_CheckParty_DeletionPending(t *testing.T) {
	checker := &PartyCheckerRPC{
		rpcClient: &mockRPCRequester{response: []byte(`{"id":"p1","status":"DeletionPending"}`)},
	}
	_, err := checker.CheckParty(context.Background(), "p1")
	assert.Error(t, err)
	assert.ErrorIs(t, err, domain.ErrPartyDeletionPending)
}

func TestPartyCheckerRPC_CheckParty_NotFound(t *testing.T) {
	checker := &PartyCheckerRPC{
		rpcClient: &mockRPCRequester{response: []byte(`{"status":""}`)},
	}
	_, err := checker.CheckParty(context.Background(), "p1")
	assert.Error(t, err)
	assert.ErrorIs(t, err, domain.ErrPartyNotFound)
}

// An error envelope is classified by its code: only NOT_FOUND is "party not found".
func TestPartyCheckerRPC_CheckParty_ErrorEnvelopes(t *testing.T) {
	tests := []struct {
		name         string
		response     string
		wantNotFound bool
		wantContains string
	}{
		{"not found", `{"error":"not found","code":"NOT_FOUND"}`, true, ""},
		{"transient internal error", `{"error":"internal error","code":"INTERNAL"}`, false, `code "INTERNAL"`},
		{"invalid input", `{"error":"id is required","code":"INVALID_INPUT"}`, false, `code "INVALID_INPUT"`},
		{"unauthenticated, no code", `{"error":"missing Authorization header"}`, false, "missing Authorization header"},
		{"code without message", `{"code":"INTERNAL"}`, false, `code "INTERNAL"`},
		{"unknown code", `{"error":"boom","code":"WEIRD"}`, false, `code "WEIRD"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			checker := &PartyCheckerRPC{rpcClient: &mockRPCRequester{response: []byte(tt.response)}}
			_, err := checker.CheckParty(context.Background(), "p1")
			require.Error(t, err)
			assert.Equal(t, tt.wantNotFound, errors.Is(err, domain.ErrPartyNotFound))
			assert.NotErrorIs(t, err, domain.ErrPartyDeleted)
			if tt.wantContains != "" {
				assert.Contains(t, err.Error(), tt.wantContains)
			}
		})
	}
}

func TestPartyCheckerRPC_CheckParty_RPCError(t *testing.T) {
	checker := &PartyCheckerRPC{
		rpcClient: &mockRPCRequester{err: errors.New("connection refused")},
	}
	_, err := checker.CheckParty(context.Background(), "p1")
	assert.Error(t, err)
}

func TestPartyCheckerRPC_CheckParty_InvalidJSON(t *testing.T) {
	checker := &PartyCheckerRPC{
		rpcClient: &mockRPCRequester{response: []byte(`not json`)},
	}
	_, err := checker.CheckParty(context.Background(), "p1")
	assert.Error(t, err)
}

func TestNewPartyCheckerRPC_NotNil(t *testing.T) {
	// Constructor must return a non-nil checker even with a nil client.
	checker := NewPartyCheckerRPC(nil)
	assert.NotNil(t, checker)
}
