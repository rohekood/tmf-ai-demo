package domain

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// AnyType in a rule matches every ticket type of its severity.
const AnyType = "*"

// SLARules is the TMF623 rule table: the time a ticket may stay open before it breaches, keyed by
// "severity/ticketType". A rule with the type AnyType ("major/*") is the default of a severity;
// a more specific rule wins. Durations are configuration (ParseSLARules), the defaults are
// DefaultSLARules.
type SLARules map[string]time.Duration

func slaKey(severity, ticketType string) string { return severity + "/" + ticketType }

// DefaultSLARules covers every severity, so every ticket gets a clock: critical 4h, major 8h,
// minor 72h, with a tighter 4h for a fulfilment fallout (a customer is waiting for an order) and
// 24h for a credit review. They are defaults to be overridden per deployment, not owner figures.
func DefaultSLARules() SLARules {
	return SLARules{
		slaKey(SeverityCritical, AnyType):            4 * time.Hour,
		slaKey(SeverityMajor, AnyType):               8 * time.Hour,
		slaKey(SeverityMinor, AnyType):               72 * time.Hour,
		slaKey(SeverityMajor, TypeFulfilmentFallout): 4 * time.Hour,
		slaKey(SeverityMinor, TypeCreditReview):      24 * time.Hour,
	}
}

// Duration returns the allowed time of the severity and type: the exact rule, else the severity's
// AnyType rule; false when neither exists.
func (r SLARules) Duration(severity, ticketType string) (time.Duration, bool) {
	if d, ok := r[slaKey(severity, ticketType)]; ok {
		return d, true
	}
	d, ok := r[slaKey(severity, AnyType)]
	return d, ok
}

// ParseSLARules returns the default rules with the overrides of spec applied: comma separated
// "severity/type=duration" entries (type or AnyType, a Go duration such as 90m), for example
// "major/*=2h,minor/creditReview=48h". An empty spec is the defaults.
func ParseSLARules(spec string) (SLARules, error) {
	rules := DefaultSLARules()
	if strings.TrimSpace(spec) == "" {
		return rules, nil
	}
	for _, entry := range strings.Split(spec, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(entry), "=")
		severity, ticketType, hasType := strings.Cut(key, "/")
		switch {
		case !ok || !hasType:
			return nil, fmt.Errorf("SLA rule %q is not severity/type=duration", entry)
		case severity != SeverityMinor && severity != SeverityMajor && severity != SeverityCritical:
			return nil, fmt.Errorf("SLA rule %q: severity must be minor, major or critical", entry)
		case ticketType == "" || tooLong(ticketType, maxTypeLen):
			return nil, fmt.Errorf("SLA rule %q: the type is required, at most %d characters (or %s)", entry, maxTypeLen, AnyType)
		}
		d, err := time.ParseDuration(value)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("SLA rule %q: the duration must be a positive Go duration such as 90m", entry)
		}
		rules[slaKey(severity, ticketType)] = d
	}
	return rules, nil
}

// String lists the rules sorted, for the startup log.
func (r SLARules) String() string {
	parts := make([]string, 0, len(r))
	for k, d := range r {
		parts = append(parts, k+"="+d.String())
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}
