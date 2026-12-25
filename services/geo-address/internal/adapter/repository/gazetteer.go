package repository

import (
	"context"
	"database/sql"
	"fmt"

	"gorm.io/gorm"

	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports"
)

// Gazetteer is the PostgreSQL street-level coverage (the gazetteer_ranges table, which an
// operator loads: scripts/seed/seed-gazetteer.sh). The service only reads it.
type Gazetteer struct{ db *gorm.DB }

var _ ports.Gazetteer = (*Gazetteer)(nil)

// NewGazetteer returns the gazetteer over db.
func NewGazetteer(db *gorm.DB) *Gazetteer { return &Gazetteer{db: db} }

// lookupSQL finds the entries of the address's street that cover its house number ($3, NULL when
// the address has none, which only a whole-street entry covers) and takes the most specific one:
// the narrowest range, a one-sided range over an 'all' one, then the lowest id. The names are
// compared through gazetteer_key, the function that built the stored keys.
const lookupSQL = `SELECT zone_id, technology FROM gazetteer_ranges
WHERE city_key = gazetteer_key(?) AND street_key = gazetteer_key(?)
  AND (number_from IS NULL
       OR (?::int IS NOT NULL AND number_from <= ?::int AND number_to >= ?::int
           AND (parity = 'all' OR (parity = 'odd') = (?::int % 2 = 1))))
ORDER BY (number_to - number_from) NULLS LAST, (parity = 'all'), id
LIMIT 1`

// Lookup returns the coverage of the address's street and house number. The statement's
// parameters are the address, so a failure is returned without them: the driver's error names the
// statement, not its values.
func (g *Gazetteer) Lookup(ctx context.Context, a domain.Address) (domain.Coverage, bool, error) {
	n := sql.NullInt32{}
	if v, ok := domain.HouseNumber(a.Number); ok {
		n = sql.NullInt32{Int32: int32(v), Valid: true} //nolint:gosec // at most nine digits, see HouseNumber
	}
	var found []struct{ ZoneID, Technology string }
	err := g.db.WithContext(ctx).Raw(lookupSQL, a.City, a.Street, n, n, n, n).Scan(&found).Error
	if err != nil {
		return domain.Coverage{}, false, fmt.Errorf("db look up gazetteer failed: %w", err)
	}
	if len(found) == 0 {
		return domain.Coverage{}, false, nil
	}
	return domain.Coverage{Zone: found[0].ZoneID, Technology: found[0].Technology}, true, nil
}
