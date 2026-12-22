package rabbitmq

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pkgrmq "tmf/pkg/rabbitmq"
	"tmf/services/party-management/internal/domain"
)

type mockRPCRequester struct {
	response []byte
	err      error

	exchange   string
	routingKey string
	payload    any
	headers    map[string]any
}

func (m *mockRPCRequester) RequestWithHeaders(_ context.Context, exchange, routingKey string, payload any, headers map[string]any) ([]byte, error) {
	m.exchange, m.routingKey, m.payload, m.headers = exchange, routingKey, payload, headers
	return m.response, m.err
}

func TestCustomerCheckerRPC_HasCustomers_Found(t *testing.T) {
	checker := &CustomerCheckerRPC{
		rpcClient: &mockRPCRequester{response: []byte(`[{"id":"c1"}]`)},
	}
	has, err := checker.HasCustomers(context.Background(), "p1")
	assert.NoError(t, err)
	assert.True(t, has)
}

func TestCustomerCheckerRPC_HasCustomers_None(t *testing.T) {
	checker := &CustomerCheckerRPC{
		rpcClient: &mockRPCRequester{response: []byte(`[]`)},
	}
	has, err := checker.HasCustomers(context.Background(), "p1")
	assert.NoError(t, err)
	assert.False(t, has)
}

func TestCustomerCheckerRPC_HasCustomers_RPCError(t *testing.T) {
	checker := &CustomerCheckerRPC{
		rpcClient: &mockRPCRequester{err: errors.New("timeout")},
	}
	has, err := checker.HasCustomers(context.Background(), "p1")
	assert.Error(t, err)
	assert.False(t, has)
}

// The pre-check must fail closed: anything that is not the array of customers is an error, never
// "no customers" (which would let the delete proceed).
func TestCustomerCheckerRPC_HasCustomers_ErrorEnvelopeFailsClosed(t *testing.T) {
	checker := &CustomerCheckerRPC{
		rpcClient: &mockRPCRequester{response: []byte(`{"error":"missing Authorization header"}`)},
	}
	has, err := checker.HasCustomers(context.Background(), "p1")
	require.Error(t, err)
	assert.False(t, has)
	assert.Contains(t, err.Error(), "missing Authorization header")
}

func TestCustomerCheckerRPC_HasCustomers_UnparsableFailsClosed(t *testing.T) {
	for name, body := range map[string]string{
		"not json":          `not json`,
		"object no error":   `{"foo":"bar"}`,
		"null":              `null`,
		"empty reply":       ``,
		"scalar":            `42`,
		"error not a text":  `{"error":42}`,
		"empty error field": `{"error":""}`,
	} {
		t.Run(name, func(t *testing.T) {
			checker := &CustomerCheckerRPC{rpcClient: &mockRPCRequester{response: []byte(body)}}
			has, err := checker.HasCustomers(context.Background(), "p1")
			require.Error(t, err)
			assert.False(t, has)
		})
	}
}

func TestCustomerCheckerRPC_HasCustomers_ForwardsCallerAuthorization(t *testing.T) {
	rpc := &mockRPCRequester{response: []byte(`[]`)}
	checker := &CustomerCheckerRPC{rpcClient: rpc}
	ctx := context.WithValue(context.Background(), domain.AuthContextKey, "Bearer caller-token")

	has, err := checker.HasCustomers(ctx, "p1")
	require.NoError(t, err)
	assert.False(t, has)
	assert.Equal(t, "tmf.customer", rpc.exchange)
	assert.Equal(t, "query.customer.search", rpc.routingKey)
	assert.Equal(t, map[string]string{"partyId": "p1"}, rpc.payload)
	assert.Equal(t, map[string]any{pkgrmq.HeaderAuthorization: "Bearer caller-token"}, rpc.headers)
}

func TestCustomerCheckerRPC_HasCustomers_NoTokenSendsNoAuthorization(t *testing.T) {
	rpc := &mockRPCRequester{response: []byte(`[]`)}
	checker := &CustomerCheckerRPC{rpcClient: rpc}

	_, err := checker.HasCustomers(context.Background(), "p1")
	require.NoError(t, err)
	assert.NotContains(t, rpc.headers, pkgrmq.HeaderAuthorization)

	ctx := context.WithValue(context.Background(), domain.AuthContextKey, "")
	_, err = checker.HasCustomers(ctx, "p1")
	require.NoError(t, err)
	assert.NotContains(t, rpc.headers, pkgrmq.HeaderAuthorization)
}

func TestNewCustomerCheckerRPC_NotNil(t *testing.T) {
	// Constructor must return a non-nil checker even with a nil client.
	checker := NewCustomerCheckerRPC(nil)
	assert.NotNil(t, checker)
}

// Only customers the customer-management saga counts as active block the delete: every status
// except exactly "Closed" and "Suspended" (case-sensitive, so an empty or unknown status counts).
func TestCustomerCheckerRPC_HasCustomers_OnlyActiveBlocks(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want bool
	}{
		"closed only":         {`[{"id":"c1","status":"Closed"}]`, false},
		"suspended only":      {`[{"id":"c1","status":"Suspended"}]`, false},
		"closed and suspend":  {`[{"status":"Closed"},{"status":"Suspended"}]`, false},
		"active":              {`[{"id":"c1","status":"Active"}]`, true},
		"mixed closed active": {`[{"status":"Closed"},{"status":"Active"}]`, true},
		"mixed suspended act": {`[{"status":"Suspended"},{"status":"Active"}]`, true},
		"lowercase closed":    {`[{"status":"closed"}]`, true},
		"empty status":        {`[{"id":"c1"}]`, true},
		"unknown status":      {`[{"status":"Pending"}]`, true},
		"null element":        {`[null]`, true},
	} {
		t.Run(name, func(t *testing.T) {
			checker := &CustomerCheckerRPC{rpcClient: &mockRPCRequester{response: []byte(tc.body)}}
			has, err := checker.HasCustomers(context.Background(), "p1")
			require.NoError(t, err)
			assert.Equal(t, tc.want, has)
		})
	}
}

func TestCustomerCheckerRPC_HasCustomers_MalformedElementFailsClosed(t *testing.T) {
	for name, body := range map[string]string{
		"scalar element":      `[42]`,
		"status not a string": `[{"status":5}]`,
	} {
		t.Run(name, func(t *testing.T) {
			checker := &CustomerCheckerRPC{rpcClient: &mockRPCRequester{response: []byte(body)}}
			has, err := checker.HasCustomers(context.Background(), "p1")
			require.Error(t, err)
			assert.False(t, has)
		})
	}
}
