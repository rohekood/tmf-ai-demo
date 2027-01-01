package domain

import "time"

// The retention of the address register (docs/ARCHITECTURE.md, "Retention of the register").
//
// TMF673 has no lifecycle for a geographic address and TMF645 none for the register behind it, so
// the period is this service's decision: an address is kept for RetentionDefault after the last
// time it was validated or read, and then deleted. The value is a recommendation, not a decided
// business value, so it is configuration (GEO_ADDRESS_RETENTION_DAYS) within the bounds below.
const (
	// RetentionDefault is the period an address is kept after it was last seen: a year is longer
	// than an order, its installation and the first bills that hold the id as a place, and short
	// enough that a household that moved is gone within a year.
	RetentionDefault = 365 * 24 * time.Hour
	// RetentionMin is the shortest period the service accepts. It is well above TouchAfter, so
	// an address the service is about to expire is always one the last-seen bucket has not hidden.
	RetentionMin = 7 * 24 * time.Hour
	// RetentionMax is the longest period the service accepts (ten years): a longer period is not
	// a retention policy.
	RetentionMax = 3650 * 24 * time.Hour
	// TouchAfter is the width of the last-seen bucket: a read or a repeated validation moves
	// last_seen_at only when it is older than this, so a busy address is written once a day, not
	// once a request.
	TouchAfter = 24 * time.Hour
)
