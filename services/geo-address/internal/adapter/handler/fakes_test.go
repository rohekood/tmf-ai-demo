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

// memRecords is an in-memory ports.Records: ids are canonical UUIDs counted up; err, when set,
// fails every call, and lastFilter is the filter of the last list.
type memRecords struct {
	validations map[string]domain.Validation
	checks      []domain.Check
	err         error
	lastFilter  domain.CheckFilter
}

func newMemRecords() *memRecords { return &memRecords{validations: map[string]domain.Validation{}} }

func (m *memRecords) nextID(n int) string { return fmt.Sprintf("11111111-0000-4000-8000-%012d", n) }

func (m *memRecords) SaveValidation(_ context.Context, v domain.Validation) (domain.Validation, error) {
	if m.err != nil {
		return domain.Validation{}, m.err
	}
	v.ID = m.nextID(len(m.validations) + 1)
	m.validations[v.ID] = v
	return v, nil
}

func (m *memRecords) FindValidation(_ context.Context, id string) (domain.Validation, error) {
	if m.err != nil {
		return domain.Validation{}, m.err
	}
	v, ok := m.validations[id]
	if !ok {
		return domain.Validation{}, domain.ErrUnknownResource
	}
	return v, nil
}

func (m *memRecords) SaveCheck(_ context.Context, c domain.Check) (domain.Check, error) {
	if m.err != nil {
		return domain.Check{}, m.err
	}
	c.ID = m.nextID(100 + len(m.checks) + 1)
	m.checks = append(m.checks, c)
	return c, nil
}

func (m *memRecords) FindCheck(_ context.Context, id string) (domain.Check, error) {
	if m.err != nil {
		return domain.Check{}, m.err
	}
	for _, c := range m.checks {
		if c.ID == id {
			return c, nil
		}
	}
	return domain.Check{}, domain.ErrUnknownResource
}

// ListChecks returns the checks newest-saved first that have an item of the filter's
// specification (the fake does not model results), paged.
func (m *memRecords) ListChecks(_ context.Context, f domain.CheckFilter) ([]domain.Check, int, error) {
	m.lastFilter = f
	if m.err != nil {
		return nil, 0, m.err
	}
	var match []domain.Check
	for i := len(m.checks) - 1; i >= 0; i-- {
		for _, it := range m.checks[i].Items {
			if f.SpecificationID == "" || it.SpecificationID == f.SpecificationID {
				match = append(match, m.checks[i])
				break
			}
		}
	}
	total := len(match)
	if f.Offset >= len(match) {
		return nil, total, nil
	}
	match = match[f.Offset:]
	return match[:min(f.Limit, len(match))], total, nil
}
