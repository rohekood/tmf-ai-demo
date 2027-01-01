package main

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"tmf/pkg/envconfig"
	"tmf/services/billing-invoicing/internal/core/domain"
)

// defaultDunningInterval is how often a replica works the overdue bills, unless DUNNING_INTERVAL
// says otherwise: the schedule is in days, so an hour is fine.
const defaultDunningInterval = time.Hour

// dunningSettings is the dunning worker's configuration.
type dunningSettings struct {
	enabled  bool
	interval time.Duration
	policy   domain.DunningPolicy
}

// dunningFromEnv reads the dunning settings. DUNNING_ENABLED (default false: nothing is reminded or
// suspended until an operator turns it on, and the business values below are reviewed) starts the
// worker; DUNNING_INTERVAL (default 1h) is its period. The schedule is a placeholder until the owner
// decides it (domain.DefaultDunningPolicy): DUNNING_PAYMENT_TERMS_DAYS (14), DUNNING_GRACE_DAYS (3),
// DUNNING_REMINDER_DAYS (comma separated days after the bill is overdue, default "3,10"; "none" for
// no reminders), DUNNING_SUSPEND_AFTER_DAYS (30; 0 never asks for a suspension) and
// DUNNING_SUSPEND_MIN_AMOUNT (cents, default 0: any amount). Anything unparsable is an error, so a
// typo never silently changes when customers are chased.
func dunningFromEnv(getEnv func(string) string) (dunningSettings, error) {
	s := dunningSettings{policy: domain.DefaultDunningPolicy()}
	var err error
	if raw := getEnv("DUNNING_ENABLED"); raw != "" {
		if s.enabled, err = strconv.ParseBool(raw); err != nil {
			return s, fmt.Errorf("DUNNING_ENABLED must be true or false, got %q", raw)
		}
	}
	if s.interval, err = envconfig.PositiveDuration("DUNNING_INTERVAL", getEnv("DUNNING_INTERVAL"), defaultDunningInterval, "1h"); err != nil {
		return s, err
	}
	p := &s.policy
	for _, f := range []struct {
		name string
		to   *int
	}{{"DUNNING_PAYMENT_TERMS_DAYS", &p.PaymentTermsDays}, {"DUNNING_GRACE_DAYS", &p.GraceDays}, {"DUNNING_SUSPEND_AFTER_DAYS", &p.SuspendAfterDays}} {
		if *f.to, err = envconfig.IntAtLeast(f.name, getEnv(f.name), *f.to, 0); err != nil {
			return s, err
		}
	}
	minAmount, err := envconfig.IntAtLeast("DUNNING_SUSPEND_MIN_AMOUNT", getEnv("DUNNING_SUSPEND_MIN_AMOUNT"), 0, 0)
	if err != nil {
		return s, err
	}
	p.SuspendMinAmount = int64(minAmount)
	if p.ReminderDays, err = reminderDays(getEnv("DUNNING_REMINDER_DAYS"), p.ReminderDays); err != nil {
		return s, err
	}
	return s, p.Validate()
}

// reminderDays parses the comma separated reminder days: empty is def, "none" is no reminders.
func reminderDays(raw string, def []int) ([]int, error) {
	switch raw {
	case "":
		return def, nil
	case "none":
		return nil, nil
	}
	var days []int
	for _, part := range strings.Split(raw, ",") {
		d, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil {
			return nil, fmt.Errorf("invalid DUNNING_REMINDER_DAYS %q: want comma separated days such as 3,10, or none", raw)
		}
		days = append(days, d)
	}
	return days, nil
}
