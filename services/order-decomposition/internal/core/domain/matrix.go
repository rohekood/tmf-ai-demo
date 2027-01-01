package domain

import (
	"strconv"
	"strings"
)

// ServiceCharacteristic is a TMF641 service characteristic: a name and the value a service order
// item sets for it.
type ServiceCharacteristic struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// SiteIDCharacteristic is the service characteristic that carries the place id of the customer's
// site: personal data (docs/architecture/PERSONAL_DATA.md s.3.12), stripped when the customer is erased.
const SiteIDCharacteristic = "SiteID"

// matrixRow is one row of the decomposition matrix of docs/ANALYSIS_BROADBAND.md s.5.2: the
// product characteristic (any of keys, as the order item's productConfig spells it) and the
// service characteristic it sets, with the value logic.
type matrixRow struct {
	keys      []string
	attribute string
	value     func(product string) (string, bool)
}

// matrix is the value logic of s.5.2, kept in code: it is keyed by what the customer configured
// (a product characteristic) and the catalog holds neither side of it. The names a service order
// item may carry are still the catalog's: a specification that does not declare the attribute
// gets none.
var matrix = []matrixRow{
	{keys: []string{"Speed", "DownloadSpeed"}, attribute: "ProfileID", value: profileForSpeed},
	{keys: []string{"SLA"}, attribute: "QoS", value: qosForSLA},
	// SiteID is Lookup(place) in the matrix; there is no site lookup service yet, so the place id
	// itself names the site.
	{keys: []string{"Place"}, attribute: SiteIDCharacteristic, value: func(place string) (string, bool) { return place, place != "" }},
}

// profileForSpeed maps the Speed=1000 row to its Radius profile: "1000", "1000Mbps" (any case,
// spaces ignored). Any other speed has no row in the matrix.
func profileForSpeed(speed string) (string, bool) {
	n, err := strconv.Atoi(strings.TrimSuffix(strings.ToLower(strings.ReplaceAll(speed, " ", "")), "mbps"))
	if err != nil || n != 1000 {
		return "", false
	}
	return "PROFILE_1G_GOLD", true
}

// qosForSLA maps the SLA=BestEffort row to the best-effort QoS class.
func qosForSLA(sla string) (string, bool) { return "BE", sla == "BestEffort" }

// MatrixCharacteristics derives the service characteristics of an item from the product
// configuration the order carried (productConfig, a map of strings or numbers) by the matrix of
// docs/ANALYSIS_BROADBAND.md s.5.2, keeping the attributes the service specification declares.
// Rows come out in matrix order; a configuration no row matches yields none.
func MatrixCharacteristics(config map[string]any, declared []string) []ServiceCharacteristic {
	var out []ServiceCharacteristic
	for _, row := range matrix {
		if !contains(declared, row.attribute) {
			continue
		}
		for _, key := range row.keys {
			raw, ok := config[key]
			if !ok {
				continue
			}
			var text string
			switch v := raw.(type) {
			case string:
				text = v
			case float64:
				text = strconv.FormatFloat(v, 'f', -1, 64)
			default:
				continue
			}
			if value, ok := row.value(text); ok {
				out = append(out, ServiceCharacteristic{Name: row.attribute, Value: value})
				break
			}
		}
	}
	return out
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
