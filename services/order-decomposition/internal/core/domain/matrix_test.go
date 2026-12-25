package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/services/order-decomposition/internal/core/domain"
)

var all = []string{"ProfileID", "VlanID", "QoS", "SiteID"}

// The matrix of docs/ANALYSIS_BROADBAND.md s.5.2.
func TestMatrixCharacteristics(t *testing.T) {
	tests := []struct {
		name     string
		config   map[string]any
		declared []string
		want     []domain.ServiceCharacteristic
	}{
		{"the whole matrix row set", map[string]any{"Speed": "1000", "SLA": "BestEffort", "Place": "Addr_55"}, all,
			[]domain.ServiceCharacteristic{{Name: "ProfileID", Value: "PROFILE_1G_GOLD"}, {Name: "QoS", Value: "BE"}, {Name: "SiteID", Value: "Addr_55"}}},
		{"speed as DownloadSpeed with a unit", map[string]any{"DownloadSpeed": "1000Mbps"}, all,
			[]domain.ServiceCharacteristic{{Name: "ProfileID", Value: "PROFILE_1G_GOLD"}}},
		{"speed as a JSON number", map[string]any{"Speed": float64(1000)}, all,
			[]domain.ServiceCharacteristic{{Name: "ProfileID", Value: "PROFILE_1G_GOLD"}}},
		{"speed with spaces and a lower case unit", map[string]any{"Speed": " 1000 mbps "}, all,
			[]domain.ServiceCharacteristic{{Name: "ProfileID", Value: "PROFILE_1G_GOLD"}}},
		{"a speed the matrix has no row for", map[string]any{"Speed": "100"}, all, nil},
		{"a speed that is not a number", map[string]any{"Speed": "fast"}, all, nil},
		{"another SLA", map[string]any{"SLA": "Gold"}, all, nil},
		{"an empty place", map[string]any{"Place": ""}, all, nil},
		{"a place of another type is ignored", map[string]any{"Place": true}, all, nil},
		{"an attribute the specification does not declare is left out", map[string]any{"Speed": "1000", "SLA": "BestEffort", "Place": "A"},
			[]string{"VlanID", "QoS"}, []domain.ServiceCharacteristic{{Name: "QoS", Value: "BE"}}},
		{"no configuration", nil, all, nil},
		{"nothing declared", map[string]any{"Speed": "1000"}, nil, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, domain.MatrixCharacteristics(tc.config, tc.declared))
		})
	}
}
