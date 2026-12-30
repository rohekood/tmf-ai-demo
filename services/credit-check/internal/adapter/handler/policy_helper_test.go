package handler_test

import "tmf/services/credit-check/internal/core/domain"

// mustPolicy builds a policy from limits the test knows to be valid.
func mustPolicy(exempt []string, limits map[string]domain.Limits) domain.Policy {
	p, err := domain.NewPolicy(exempt, limits)
	if err != nil {
		panic(err)
	}
	return p
}
