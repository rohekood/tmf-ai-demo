package identity

import (
	"context"
	"errors"
	"sync"

	"tmf/pkg/erasure"
)

// Metadata keys of the user's app_metadata, as the Login Action reads them.
const (
	MetaCustomerID     = "customer_id"
	MetaCustomerErased = "customer_erased"
)

// Mock is the in-memory Provider for tests and the dev stack. It is a test double: the BFF refuses
// to start with it in production unless that is allowed explicitly (internal/config).
type Mock struct {
	mu    sync.Mutex
	users map[string]map[string]any
}

// NewMock returns an empty Mock.
func NewMock() *Mock { return &Mock{users: map[string]map[string]any{}} }

// SetCustomerID implements Provider.
func (m *Mock) SetCustomerID(_ context.Context, userID, customerID string) error {
	if userID == "" || customerID == "" {
		return errors.New("identity: user id and customer id are required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	meta := m.users[userID]
	if meta == nil {
		meta = map[string]any{}
		m.users[userID] = meta
	}
	meta[MetaCustomerID] = customerID
	delete(meta, MetaCustomerErased)
	return nil
}

// ClearCustomerID implements Provider.
func (m *Mock) ClearCustomerID(_ context.Context, customerID string) error {
	if customerID == "" {
		return errors.New("identity: customer id is required")
	}
	want := erasure.CanonicalCustomerID(customerID)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, meta := range m.users {
		if id, _ := meta[MetaCustomerID].(string); id != "" && erasure.CanonicalCustomerID(id) == want {
			delete(meta, MetaCustomerID)
			meta[MetaCustomerErased] = true
		}
	}
	return nil
}

// AppMetadata returns a copy of the user's app_metadata (nil for an unknown user).
func (m *Mock) AppMetadata(userID string) map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	meta, ok := m.users[userID]
	if !ok {
		return nil
	}
	out := make(map[string]any, len(meta))
	for k, v := range meta {
		out[k] = v
	}
	return out
}

// Claim is what the Login Action customer-id-claim.js would put in the user's access token: the
// canonical customer id while app_metadata.customer_id is set and customer_erased is not.
func (m *Mock) Claim(userID string) (string, bool) {
	meta := m.AppMetadata(userID)
	id, _ := meta[MetaCustomerID].(string)
	if id == "" || meta[MetaCustomerErased] != nil {
		return "", false
	}
	return erasure.CanonicalCustomerID(id), true
}
