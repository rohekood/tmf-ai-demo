package repository_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/geo-address/internal/adapter/gis"
	"tmf/services/geo-address/internal/adapter/repository"
	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports/giscontract"
)

// entry adds a gazetteer row; from and to are NULL for a whole street.
func entry(t *testing.T, db *gorm.DB, city, street string, from, to any, parity, zone, tech string) {
	t.Helper()
	require.NoError(t, db.Exec(`INSERT INTO gazetteer_ranges (city, street, number_from, number_to, parity, zone_id, technology)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, city, street, from, to, parity, zone, tech).Error)
}

func lookup(t *testing.T, g *repository.Gazetteer, street, number, city string) (domain.Coverage, bool) {
	t.Helper()
	c, ok, err := g.Lookup(context.Background(), domain.Address{Street: street, Number: number, City: city})
	require.NoError(t, err)
	return c, ok
}

func TestGazetteerLookup(t *testing.T) {
	db := migratedDB(t, "geo_gazetteer_lookup")
	g := repository.NewGazetteer(db)

	entry(t, db, "Berlin", "Main St", nil, nil, "all", "ZONE_WHOLE", "GPON")
	entry(t, db, "Berlin", "Main St", 1, 99, "odd", "ZONE_ODD", "FTTH")
	entry(t, db, "Berlin", "Main St", 2, 98, "even", "ZONE_EVEN", "VDSL")
	entry(t, db, "Berlin", "Main St", 40, 60, "all", "ZONE_MID", "DOCSIS")
	entry(t, db, "Berlin", "Main St", 50, 50, "all", "ZONE_50", "FWA")
	entry(t, db, "Hamburg", "Main St", 1, 10, "all", "ZONE_HH", "GPON")

	for name, tc := range map[string]struct {
		street, number, city string
		zone, tech           string
		found                bool
	}{
		"whole street, no number":          {"Main St", "", "Berlin", "ZONE_WHOLE", "GPON", true},
		"whole street, non numeric number": {"Main St", "Haus", "Berlin", "ZONE_WHOLE", "GPON", true},
		"odd side":                         {"Main St", "7", "Berlin", "ZONE_ODD", "FTTH", true},
		"odd side with a suffix":           {"Main St", "7a", "Berlin", "ZONE_ODD", "FTTH", true},
		"even side":                        {"Main St", "8", "Berlin", "ZONE_EVEN", "VDSL", true},
		"range bounds are inclusive":       {"Main St", "99", "Berlin", "ZONE_ODD", "FTTH", true},
		"narrower range wins":              {"Main St", "42", "Berlin", "ZONE_MID", "DOCSIS", true},
		"narrower odd range wins":          {"Main St", "41", "Berlin", "ZONE_MID", "DOCSIS", true},
		"a single house is carved out":     {"Main St", "50", "Berlin", "ZONE_50", "FWA", true},
		"beyond every range, whole street": {"Main St", "101", "Berlin", "ZONE_WHOLE", "GPON", true},
		"names ignore case and spacing":    {"  main   ST ", "7", " BERLIN", "ZONE_ODD", "FTTH", true},
		"other city":                       {"Main St", "5", "Hamburg", "ZONE_HH", "GPON", true},
		"outside the city's range":         {"Main St", "11", "Hamburg", "", "", false},
		"numberless needs a whole street":  {"Main St", "", "Hamburg", "", "", false},
		"unknown street":                   {"Side St", "1", "Berlin", "", "", false},
		"unknown city":                     {"Main St", "1", "Munich", "", "", false},
		"too long a number":                {"Main St", "1234567890", "Hamburg", "", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			c, ok := lookup(t, g, tc.street, tc.number, tc.city)
			assert.Equal(t, tc.found, ok)
			assert.Equal(t, domain.Coverage{Zone: tc.zone, Technology: tc.tech}, c)
		})
	}
}

func TestGazetteerLookupTieBreaks(t *testing.T) {
	db := migratedDB(t, "geo_gazetteer_ties")
	g := repository.NewGazetteer(db)
	// The narrowest span wins; at equal span a side beats "all", then the lowest id.
	entry(t, db, "Berlin", "Ring", 1, 9, "all", "ALL", "GPON")
	entry(t, db, "Berlin", "Ring", 1, 9, "odd", "ODD", "GPON")
	entry(t, db, "Berlin", "Ring", 1, 8, "all", "FIRST", "GPON")
	entry(t, db, "Berlin", "Ring", 0, 7, "all", "SECOND", "GPON")
	c, _ := lookup(t, g, "Ring", "3", "Berlin")
	assert.Equal(t, "FIRST", c.Zone, "the two span-7 ranges tie: the lowest id")
	c, _ = lookup(t, g, "Ring", "9", "Berlin")
	assert.Equal(t, "ODD", c.Zone)
	c, _ = lookup(t, g, "Ring", "8", "Berlin")
	assert.Equal(t, "FIRST", c.Zone)
}

func TestGazetteerSchemaRefusesBadEntries(t *testing.T) {
	db := migratedDB(t, "geo_gazetteer_schema")
	insert := func(city, street string, from, to any, parity, zone, tech string) error {
		return db.Exec(`INSERT INTO gazetteer_ranges (city, street, number_from, number_to, parity, zone_id, technology)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, city, street, from, to, parity, zone, tech).Error
	}
	assert.NoError(t, insert("Berlin", "A", nil, nil, "all", "Z", "GPON"))
	assert.Error(t, insert("berlin", " a", nil, nil, "all", "Z2", "GPON"), "one entry per normalized city, street and range")
	assert.Error(t, insert("Berlin", "B", 5, 1, "all", "Z", "GPON"), "from after to")
	assert.Error(t, insert("Berlin", "B", 1, nil, "all", "Z", "GPON"), "half a range")
	assert.Error(t, insert("Berlin", "B", nil, nil, "odd", "Z", "GPON"), "a side needs numbers")
	assert.Error(t, insert("Berlin", "B", 1, 2, "both", "Z", "GPON"), "unknown parity")
	assert.Error(t, insert("Berlin", "B", -1, 2, "all", "Z", "GPON"), "negative number")
	assert.Error(t, insert(" ", "B", nil, nil, "all", "Z", "GPON"), "blank city")
	assert.Error(t, insert("Berlin", "B", nil, nil, "all", "", "GPON"), "blank zone")
	assert.Error(t, insert("Berlin", "B", nil, nil, "all", "Z", ""), "blank technology")
}

func TestGazetteerWritesAreAudited(t *testing.T) {
	db := migratedDB(t, "geo_gazetteer_audit")
	entry(t, db, "Berlin", "Main St", nil, nil, "all", "Z", "GPON")
	var n int
	require.NoError(t, db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'gazetteer_ranges' AND action = 'I'`).Scan(&n).Error)
	assert.Equal(t, 1, n)
}

func TestGazetteerLookupFailureIsReported(t *testing.T) {
	g := repository.NewGazetteer(migratedDB(t, "geo_gazetteer_failure"))
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := g.Lookup(cancelled, domain.Address{Street: "Main St", City: "Berlin"})
	assert.ErrorContains(t, err, "db look up gazetteer failed")
}

func TestGazetteerRanges(t *testing.T) {
	db := migratedDB(t, "geo_gazetteer_ranges")
	g := repository.NewGazetteer(db)
	entry(t, db, "Berlin", "Main St", 1, 99, "odd", "Z1", "GPON")
	entry(t, db, "Berlin", "Main St", nil, nil, "all", "Z2", "GPON")
	entry(t, db, "Berlin", "Main St", 2, 98, "even", "Z3", "GPON")
	entry(t, db, "Hamburg", "Main St", 1, 10, "all", "Z4", "GPON")
	entry(t, db, "Berlin", "Side St", 5, 6, "all", "Z5", "GPON")

	got, err := g.Ranges(context.Background(), domain.Address{Street: "  main   st ", City: " BERLIN", Number: "7"})
	require.NoError(t, err)
	assert.Equal(t, []domain.Range{
		{From: 1, To: 99, Parity: "odd"}, {Whole: true, Parity: "all"}, {From: 2, To: 98, Parity: "even"},
	}, got, "the entries of the street in the city, whatever the case and spacing")

	for _, a := range []domain.Address{{Street: "Main St", City: "Munich"}, {Street: "Nowhere St", City: "Berlin"}} {
		got, err = g.Ranges(context.Background(), a)
		require.NoError(t, err)
		assert.Empty(t, got, "no entries")
	}
}

func TestGazetteerRangesFailureIsReportedWithoutTheAddress(t *testing.T) {
	g := repository.NewGazetteer(migratedDB(t, "geo_gazetteer_ranges_failure"))
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := g.Ranges(cancelled, domain.Address{Street: "Secretstrasse", City: "Hiddenstadt"})
	require.ErrorContains(t, err, "db list gazetteer ranges failed")
	assert.NotContains(t, err.Error(), "Secretstrasse")
}

// The stand-in GIS over the PostgreSQL gazetteer passes the same contract test a real provider's
// adapter must pass.
func TestGazetteerBackedStandInPassesTheGISContract(t *testing.T) {
	db := migratedDB(t, "geo_gis_contract")
	entry(t, db, "Berlin", "Main St", 1, 99, "odd", "ZONE_ODD", "FTTH")
	entry(t, db, "Berlin", "Main St", 2, 98, "even", "ZONE_EVEN", "GPON")

	giscontract.Run(t, gis.NewStandIn(domain.NewFootprint([]string{"Nowhere"}), repository.NewGazetteer(db), false), giscontract.Fixture{
		Served:        domain.Address{Street: "Main St", Number: "5", City: "Berlin"},
		Unserved:      domain.Address{Street: "Main St", Number: "5", City: "Nowhere"},
		Ranged:        domain.Address{Street: "Main St", City: "Berlin"},
		UnknownStreet: domain.Address{Street: "Side St", City: "Berlin"},
	})
}
