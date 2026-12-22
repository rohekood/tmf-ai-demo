package rabbitmq

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	pkgrmq "tmf/pkg/rabbitmq"
	"tmf/services/party-management/internal/domain"
)

const (
	customerExchange    = "tmf.customer"
	queryCustomerSearch = "query.customer.search"
	customerRPCTimeout  = 5 * time.Second
)

// rpcRequester is a narrow interface satisfied by *pkgrmq.RPCClient.
type rpcRequester interface {
	RequestWithHeaders(ctx context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error)
}

// CustomerCheckerRPC implements CustomerChecker via a synchronous RPC call to customer-management.
type CustomerCheckerRPC struct {
	rpcClient rpcRequester
}

func NewCustomerCheckerRPC(rpcClient *pkgrmq.RPCClient) *CustomerCheckerRPC {
	return &CustomerCheckerRPC{rpcClient: rpcClient}
}

// HasCustomers returns true if customer-management reports at least one customer for the given
// partyID. It fails closed: a failed RPC, an error envelope (for instance a rejected token) or any
// reply that is not a JSON array of customers is an error, never "no customers".
//
// The caller's Authorization (stored by the handler under domain.AuthContextKey) is forwarded as an
// explicit header: customer-management requires it on query.customer.search. It is passed
// explicitly, not through the context key pkg/rabbitmq injects from, so that no other publish made
// with the same context (RPC replies, outbox rows) can ever carry the token.
func (c *CustomerCheckerRPC) HasCustomers(ctx context.Context, partyID string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, customerRPCTimeout)
	defer cancel()

	var headers map[string]any
	if auth, ok := ctx.Value(domain.AuthContextKey).(string); ok && auth != "" {
		headers = map[string]any{pkgrmq.HeaderAuthorization: auth}
	}

	payload := map[string]string{"partyId": partyID}
	responseBytes, err := c.rpcClient.RequestWithHeaders(ctx, customerExchange, queryCustomerSearch, payload, headers)
	if err != nil {
		return false, fmt.Errorf("customer check RPC failed: %w", err)
	}

	var result []any
	if err := json.Unmarshal(responseBytes, &result); err != nil || result == nil {
		return false, fmt.Errorf("customer check got an unexpected reply: %s", describeReply(responseBytes))
	}

	return len(result) > 0, nil
}

// describeReply names the error text of an error envelope, or says the reply is not one. Used in
// the (logged) error only.
func describeReply(body []byte) string {
	var env struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && env.Error != "" {
		return "error reply: " + env.Error
	}
	return "not an array of customers"
}
