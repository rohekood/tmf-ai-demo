package repository

import (
	"time"

	"gorm.io/gorm"
)

// PurgeCutoff runs the retention job's cutoff expression for a payment dated at, so a test can see
// the first day after the financial year that holds it.
func PurgeCutoff(db *gorm.DB, f FinancialYearEnd, at time.Time) (time.Time, error) {
	return PurgeAt(db, f, at, 0)
}

// PurgeAt runs the retention job's purge-instant expression: the instant from which a payment dated
// at is purged, months after the end of its financial year.
func PurgeAt(db *gorm.DB, f FinancialYearEnd, at time.Time, months int) (time.Time, error) {
	var out time.Time
	args := append([]any{at.Format("2006-01-02 15:04:05")}, f.purgeArgs(months)...)
	err := db.Raw("SELECT "+f.purgeAtSQL()+" FROM (SELECT CAST(? AS timestamp) AS payment_date) p", args...).Scan(&out).Error
	return out, err
}

// SetNow replaces the eraser's clock, so a test can put the retention job at a chosen moment.
func (e *Eraser) SetNow(now func() time.Time) { e.now = now }
