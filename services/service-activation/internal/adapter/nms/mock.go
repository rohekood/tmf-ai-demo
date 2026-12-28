// Package nms is the adapter to the network management system. Only a mock exists: the first slice
// has no real network to configure, so it answers deterministically and can be told to fail.
package nms

import (
	"context"
	"fmt"
	"strings"

	"tmf/services/service-activation/internal/core/domain"
	"tmf/services/service-activation/internal/core/ports"
)

// Mock is a deterministic stand-in for the NMS and the service test. It applies every
// configuration and passes every test, except those it is configured to fail: a pattern matches a
// command whose external id or service specification id contains it. The configuration reference
// it returns is derived from the external id, so a retry gets the same one (idempotent).
type Mock struct {
	failApply []string
	failTest  []string
	// failRollback are the patterns of the configuration references whose take-back is refused.
	failRollback []string
}

var (
	_ ports.Network       = (*Mock)(nil)
	_ ports.ServiceTester = (*Mock)(nil)
)

// NewMock returns a mock that refuses the configuration of the commands matching one of the
// failApply patterns and fails the test of those matching one of failTest. Each argument is a
// comma-separated list; blank entries are ignored.
func NewMock(failApply, failTest string) *Mock {
	return &Mock{failApply: patterns(failApply), failTest: patterns(failTest)}
}

func patterns(list string) []string {
	var out []string
	for _, p := range strings.Split(list, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func matches(patterns []string, r domain.ActivationRequest) (string, bool) {
	for _, p := range patterns {
		if strings.Contains(r.ExternalID, p) || strings.Contains(r.SpecificationID, p) {
			return p, true
		}
	}
	return "", false
}

// Apply configures the service on the "network".
func (m *Mock) Apply(_ context.Context, r domain.ActivationRequest) (string, error) {
	if p, ok := matches(m.failApply, r); ok {
		return "", fmt.Errorf("%w: mock NMS is configured to refuse %q", domain.ErrRejected, p)
	}
	return "mock-nms:" + r.ExternalID, nil
}

// RefusingRollbackOf makes the mock refuse to take back the configurations whose reference contains
// one of the patterns (a comma-separated list; blank entries are ignored), the refusal of a
// deactivation. It returns the mock.
func (m *Mock) RefusingRollbackOf(list string) *Mock {
	m.failRollback = patterns(list)
	return m
}

// Rollback takes the configuration back: the mock holds none, so it succeeds, except for a
// reference it is configured to refuse (an error wrapping domain.ErrRejected).
func (m *Mock) Rollback(_ context.Context, ref string) error {
	for _, p := range m.failRollback {
		if strings.Contains(ref, p) {
			return fmt.Errorf("%w: mock NMS is configured to refuse taking back %q", domain.ErrRejected, p)
		}
	}
	return nil
}

// Test runs the post-activation service test.
func (m *Mock) Test(_ context.Context, r domain.ActivationRequest, ref string) (ports.TestResult, error) {
	if p, ok := matches(m.failTest, r); ok {
		return ports.TestResult{Detail: fmt.Sprintf("mock service test is configured to fail %q on %s", p, ref)}, nil
	}
	return ports.TestResult{Passed: true, Detail: "mock service test passed on " + ref}, nil
}
