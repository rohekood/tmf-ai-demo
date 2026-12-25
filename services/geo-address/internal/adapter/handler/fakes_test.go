package handler_test

import (
	"context"
	"fmt"

	"tmf/services/geo-address/internal/core/domain"
)

// memRegister is an in-memory ports.Register: ids are canonical UUIDs counted up, so tests read
// them back; err, when set, fails every call.
type memRegister struct {
	byAddress map[domain.Address]string
	byID      map[string]domain.Address
	err       error
}

func newMemRegister() *memRegister {
	return &memRegister{byAddress: map[domain.Address]string{}, byID: map[string]domain.Address{}}
}

func (m *memRegister) Register(_ context.Context, a domain.Address) (string, error) {
	if m.err != nil {
		return "", m.err
	}
	if id, ok := m.byAddress[a]; ok {
		return id, nil
	}
	id := fmt.Sprintf("00000000-0000-4000-8000-%012d", len(m.byID)+1)
	m.byAddress[a], m.byID[id] = id, a
	return id, nil
}

func (m *memRegister) Find(_ context.Context, id string) (domain.Address, error) {
	if m.err != nil {
		return domain.Address{}, m.err
	}
	a, ok := m.byID[id]
	if !ok {
		return domain.Address{}, domain.ErrUnknownAddress
	}
	return a, nil
}
