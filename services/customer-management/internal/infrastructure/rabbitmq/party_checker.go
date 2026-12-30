package rabbitmq

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	pkgrmq "tmf/pkg/rabbitmq"
	"tmf/services/customer-management/internal/domain"
)

const (
	partyExchange = "tmf.party"
	queryPartyGet = "query.party.get"
	// codePartyNotFound is the code of party-management's error envelope for a missing party.
	codePartyNotFound = "NOT_FOUND"
	partyRPCTimeout   = 5 * time.Second
)

// rpcRequester is a narrow interface satisfied by *pkgrmq.RPCClient.
type rpcRequester interface {
	RequestToExchange(ctx context.Context, exchange, routingKey string, payload any) ([]byte, error)
}

// PartyCheckerRPC implements PartyChecker via a synchronous RPC call to party-management.
type PartyCheckerRPC struct {
	rpcClient rpcRequester
}

func NewPartyCheckerRPC(rpcClient *pkgrmq.RPCClient) *PartyCheckerRPC {
	return &PartyCheckerRPC{rpcClient: rpcClient}
}

// CheckParty returns an error if the party does not exist or is not in Active status. On success it
// returns the party's @type (Individual or Organization, "" when party-management sent none).
//
// party-management answers a failed query.party.get with an error envelope
// {"error": <message>, "code": <code>} instead of a party. Only code NOT_FOUND means the party does
// not exist (domain.ErrPartyNotFound, which onboarding reports to the user as invalid input).
// Any other envelope (INTERNAL for a database failure, INVALID_INPUT, an unauthenticated call that
// carries no code, ...) is a failed lookup, returned as a plain error that does not wrap
// ErrPartyNotFound: the caller (HandleOnboardCustomer) replies INTERNAL for it, the code the BFF
// maps to a retryable server error, instead of telling the user their party is missing.
func (c *PartyCheckerRPC) CheckParty(ctx context.Context, partyID string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, partyRPCTimeout)
	defer cancel()

	payload := map[string]string{"id": partyID}
	responseBytes, err := c.rpcClient.RequestToExchange(ctx, partyExchange, queryPartyGet, payload)
	if err != nil {
		return "", fmt.Errorf("party lookup failed: %w", err)
	}

	var party struct {
		Type   string `json:"@type"`
		Status string `json:"status"`
		Error  string `json:"error"`
		Code   string `json:"code"`
	}
	if err := json.Unmarshal(responseBytes, &party); err != nil {
		return "", fmt.Errorf("invalid party response: %w", err)
	}

	if party.Code != "" || party.Error != "" {
		if party.Code == codePartyNotFound {
			return "", fmt.Errorf("party %s: %w", partyID, domain.ErrPartyNotFound)
		}
		return "", fmt.Errorf("party lookup failed: party-management replied code %q: %s", party.Code, party.Error)
	}

	switch party.Status {
	case "Deleted":
		return "", fmt.Errorf("party %s: %w", partyID, domain.ErrPartyDeleted)
	case "DeletionPending":
		return "", fmt.Errorf("party %s: %w", partyID, domain.ErrPartyDeletionPending)
	case "":
		return "", fmt.Errorf("party %s: %w", partyID, domain.ErrPartyNotFound)
	}

	return party.Type, nil
}
