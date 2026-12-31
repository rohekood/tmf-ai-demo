package repository

import (
	"time"

	"gorm.io/gorm"
)

// PurgeCutoff runs the retention job's cutoff expression for a payment dated at, so a test can see
// the first day after the financial year that holds it.
func PurgeCutoff(db *gorm.DB, f FinancialYearEnd, at time.Time) (time.Time, error) {
	var out time.Time
	err := db.Raw("SELECT "+f.purgeCutoffSQL()+" FROM (SELECT CAST(? AS timestamp) AS payment_date) p", at.Format("2006-01-02 15:04:05")).Scan(&out).Error
	return out, err
}

// SetNow replaces the eraser's clock, so a test can put the retention job at a chosen moment.
func (e *Eraser) SetNow(now func() time.Time) { e.now = now }
