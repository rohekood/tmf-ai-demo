package main

import (
	"fmt"
	"strconv"
	"time"

	"tmf/pkg/envconfig"
	"tmf/services/billing-invoicing/internal/core/domain"
)

// defaultCycleInterval is how often a replica looks for accounts whose bill of the month that ended
// is still to be made, unless BILL_CYCLE_INTERVAL says otherwise: the cycle is monthly, so an hour
// is fine, and a failed account is tried again within it.
const defaultCycleInterval = time.Hour

// cycleSettings is the periodic bill run's configuration.
type cycleSettings struct {
	enabled  bool
	day      int
	interval time.Duration
}

// cycleFromEnv reads the periodic bill run's settings. BILL_CYCLE_ENABLED (default false: no bill
// is made without an operator asking, until the owner has decided the cycle day, see
// gap-025-invoicing-cycle-day-decision) starts the worker; BILL_CYCLE_DAY (1 to 28, default 1) is
// the day of the month, UTC, from which the bill of the month that ended is made; BILL_CYCLE_INTERVAL
// (default 1h) is the period of the worker. Anything unparsable is an error, so a typo never
// silently moves when customers are billed.
func cycleFromEnv(getEnv func(string) string) (cycleSettings, error) {
	s := cycleSettings{day: domain.DefaultCycleDay}
	var err error
	if raw := getEnv("BILL_CYCLE_ENABLED"); raw != "" {
		if s.enabled, err = strconv.ParseBool(raw); err != nil {
			return s, fmt.Errorf("BILL_CYCLE_ENABLED must be true or false, got %q", raw)
		}
	}
	if s.day, err = envconfig.IntAtLeast("BILL_CYCLE_DAY", getEnv("BILL_CYCLE_DAY"), domain.DefaultCycleDay, 1); err != nil {
		return s, err
	}
	if err = domain.ValidateCycleDay(s.day); err != nil {
		return s, fmt.Errorf("BILL_CYCLE_DAY: %w", err)
	}
	if s.interval, err = envconfig.PositiveDuration("BILL_CYCLE_INTERVAL", getEnv("BILL_CYCLE_INTERVAL"), defaultCycleInterval, "1h"); err != nil {
		return s, err
	}
	return s, nil
}
