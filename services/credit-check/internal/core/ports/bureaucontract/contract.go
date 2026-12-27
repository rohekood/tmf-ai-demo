// Package bureaucontract is the contract test of ports.Bureau: the behaviour
// docs/interfaces/external/credit-bureau.md (section 10) requires of every adapter, as a check any
// adapter's tests can run. The stand-in passes it in internal/adapter/bureau/standin, and a real
// provider's adapter must pass it too, against the provider's sandbox in staging, with a fixture
// of subjects the sandbox is known to answer for in the stated way.
package bureaucontract

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
)

// Fixture names subjects the provider under test is known to answer in a certain way. Every query
// carries a customer id and a currency, and the ids must differ.
type Fixture struct {
	// Known is a subject with a record, and Want is what the provider reports for it.
	Known domain.BureauQuery
	Want  domain.BureauReport
	// Unknown is a subject the provider has no record of.
	Unknown domain.BureauQuery
	// Unreachable is a subject for which the provider fails as if it were unreachable (in a
	// sandbox, the subject its documentation names for that; in the stand-in, a listed id).
	Unreachable domain.BureauQuery
	// Slow is a subject whose answer takes longer than Deadline, and Deadline the context deadline
	// the check gives the call: the adapter must give up with an error by then.
	Slow     domain.BureauQuery
	Deadline time.Duration
	// Malformed is a subject for which the provider answers something that is not a valid report
	// (a missing arrears, a negative count): the adapter must fail rather than pass it on.
	Malformed domain.BureauQuery
}

// promptly is how long past a deadline, or a cancelled context, an adapter may take to return.
const promptly = 250 * time.Millisecond

func (f Fixture) problems() []string {
	var v []string
	seen := map[string]bool{}
	for _, s := range []struct {
		name string
		q    domain.BureauQuery
	}{{"Known", f.Known}, {"Unknown", f.Unknown}, {"Unreachable", f.Unreachable}, {"Slow", f.Slow}, {"Malformed", f.Malformed}} {
		switch {
		case s.q.CustomerID == "" || s.q.Currency == "":
			v = append(v, fmt.Sprintf("fixture: %s needs a customer id and a currency", s.name))
		case seen[s.q.CustomerID]:
			v = append(v, fmt.Sprintf("fixture: %s repeats the customer id of another subject", s.name))
		}
		seen[s.q.CustomerID] = true
	}
	if f.Deadline <= 0 {
		v = append(v, "fixture: Deadline must be positive")
	}
	return v
}

// Check runs the contract against b and returns every violation, none when b conforms.
func Check(ctx context.Context, b ports.Bureau, f Fixture) []string {
	if v := f.problems(); len(v) > 0 {
		return v
	}
	var v []string
	add := func(format string, args ...any) { v = append(v, fmt.Sprintf(format, args...)) }

	// Contract 1 and 3: a subject with a record, repeated calls the same.
	known, err := b.Lookup(ctx, f.Known)
	switch {
	case err != nil:
		add("Lookup of a subject with a record failed: %v", err)
	case known != f.Want:
		add("Lookup of a subject with a record must return the record unchanged: want %+v, got %+v", f.Want, known)
	}
	if again, err := b.Lookup(ctx, f.Known); err != nil || again != known {
		add("a repeated Lookup must give the first answer: %+v, then %+v, %v", known, again, err)
	}

	// Contract 2: no record is a clean report, not an error.
	unknown, err := b.Lookup(ctx, f.Unknown)
	switch {
	case err != nil:
		add("a subject with no record is not an error: %v", err)
	case unknown.DefaultsLast24Months != 0 || unknown.ArrearsAmount != 0:
		add("a subject with no record must have no defaults and no arrears, got %+v", unknown)
	default:
		if verr := unknown.Validate(f.Unknown); verr != nil {
			add("the report of a subject with no record is invalid: %v", verr)
		}
	}

	// Contract 3: unreachable is an error, never a clean report.
	if r, err := b.Lookup(ctx, f.Unreachable); err == nil {
		add("an unreachable provider must be an error, never a report, got %+v", r)
	}

	// Contract 3, 4 and 5: a slow provider is cut off by the context's deadline.
	slowCtx, cancelSlow := context.WithTimeout(ctx, f.Deadline)
	start := time.Now()
	_, err = b.Lookup(slowCtx, f.Slow)
	cancelSlow()
	switch {
	case err == nil:
		add("a provider slower than the deadline must be an error")
	case time.Since(start) > f.Deadline+promptly:
		add("Lookup took %v, past the %v deadline by more than %v", time.Since(start), f.Deadline, promptly)
	}

	// Contract 4 and 5: an invalid answer is an error, not passed on.
	if r, err := b.Lookup(ctx, f.Malformed); err == nil {
		add("a malformed or partial answer must be an error, got %+v", r)
	}

	// Contract 6: a cancelled context.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	start = time.Now()
	if _, err := b.Lookup(cancelled, f.Known); !errors.Is(err, context.Canceled) {
		add("Lookup must fail with the context's error when the context is cancelled, got %v", err)
	} else if time.Since(start) > promptly {
		add("Lookup of a cancelled context took %v", time.Since(start))
	}

	// Contract 7: no identifying data in the logs. The adapter logs through the default logger.
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	for _, q := range []domain.BureauQuery{f.Known, f.Unknown, f.Unreachable, f.Malformed} {
		_, _ = b.Lookup(ctx, q)
	}
	slog.SetDefault(previous)
	for _, q := range []domain.BureauQuery{f.Known, f.Unknown, f.Unreachable, f.Malformed} {
		if bytes.Contains(logs.Bytes(), []byte(q.CustomerID)) {
			add("the log output must not carry the subject's identifying data, but it names %q", q.CustomerID)
		}
	}
	return v
}

// Reporter is the part of *testing.T Run needs.
type Reporter interface {
	Helper()
	Error(args ...any)
}

// Run reports every violation Check finds to t, which a *testing.T fails on.
func Run(t Reporter, b ports.Bureau, f Fixture) {
	t.Helper()
	for _, msg := range Check(context.Background(), b, f) {
		t.Error(msg)
	}
}
