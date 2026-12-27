package bureaucontract_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports/bureaucontract"
)

func q(id string) domain.BureauQuery { return domain.BureauQuery{CustomerID: id, Currency: "EUR"} }

var fixture = bureaucontract.Fixture{
	Known:       q("known"),
	Want:        domain.BureauReport{DefaultsLast24Months: 1, ArrearsAmount: 20, Currency: "EUR"},
	Unknown:     q("unknown"),
	Unreachable: q("down"),
	Slow:        q("slow"),
	Deadline:    30 * time.Millisecond,
	Malformed:   q("garbage"),
}

// conforming is a bureau that follows the contract; each test overrides one behaviour through
// lookup, which sees the subject and the context first and may answer instead.
type conforming struct {
	lookup func(ctx context.Context, q domain.BureauQuery) (domain.BureauReport, bool, error)
}

func (c conforming) Lookup(ctx context.Context, query domain.BureauQuery) (domain.BureauReport, error) {
	if c.lookup != nil {
		if r, done, err := c.lookup(ctx, query); done {
			return r, err
		}
	}
	if err := ctx.Err(); err != nil {
		return domain.BureauReport{}, err
	}
	switch query.CustomerID {
	case "known":
		return fixture.Want, nil
	case "down":
		return domain.BureauReport{}, errors.New("unreachable")
	case "slow":
		<-ctx.Done()
		return domain.BureauReport{}, ctx.Err()
	case "garbage":
		return domain.BureauReport{}, errors.New("malformed answer")
	}
	return domain.BureauReport{Currency: query.Currency}, nil
}

// answer makes lookup answer for one subject.
func answer(id string, r domain.BureauReport, err error) func(context.Context, domain.BureauQuery) (domain.BureauReport, bool, error) {
	return func(_ context.Context, query domain.BureauQuery) (domain.BureauReport, bool, error) {
		return r, query.CustomerID == id, err
	}
}

func violations(b conforming, f bureaucontract.Fixture) string {
	return strings.Join(bureaucontract.Check(context.Background(), b, f), "\n")
}

func TestAConformingBureauHasNoViolation(t *testing.T) {
	assert.Empty(t, violations(conforming{}, fixture))
	bureaucontract.Run(t, conforming{}, fixture)
}

// Each broken adapter is caught by the contract, with the violation it names.
func TestBrokenBureausAreCaught(t *testing.T) {
	flaky := 0
	for name, tc := range map[string]struct {
		b    conforming
		want string
	}{
		"a known subject fails": {conforming{answer("known", domain.BureauReport{}, errors.New("boom"))},
			"Lookup of a subject with a record failed: boom"},
		"a known subject's record is altered": {conforming{answer("known", domain.BureauReport{Currency: "EUR"}, nil)},
			"must return the record unchanged"},
		"a repeated call differs": {conforming{func(_ context.Context, query domain.BureauQuery) (domain.BureauReport, bool, error) {
			if query.CustomerID != "known" {
				return domain.BureauReport{}, false, nil
			}
			flaky++
			r := fixture.Want
			if flaky%2 == 0 {
				r.ArrearsAmount++
			}
			return r, true, nil
		}}, "a repeated Lookup must give the first answer"},
		"an unknown subject is an error": {conforming{answer("unknown", domain.BureauReport{}, errors.New("not found"))},
			"a subject with no record is not an error: not found"},
		"an unknown subject has defaults": {conforming{answer("unknown", domain.BureauReport{DefaultsLast24Months: 1, Currency: "EUR"}, nil)},
			"must have no defaults and no arrears"},
		"an unknown subject has arrears": {conforming{answer("unknown", domain.BureauReport{ArrearsAmount: 1, Currency: "EUR"}, nil)},
			"must have no defaults and no arrears"},
		"an unknown subject's report has no currency": {conforming{answer("unknown", domain.BureauReport{}, nil)},
			"the report of a subject with no record is invalid"},
		"an outage is a clean report": {conforming{answer("down", domain.BureauReport{Currency: "EUR"}, nil)},
			"an unreachable provider must be an error, never a report"},
		"a slow provider answers anyway": {conforming{answer("slow", domain.BureauReport{Currency: "EUR"}, nil)},
			"a provider slower than the deadline must be an error"},
		"a slow provider ignores the deadline": {conforming{func(ctx context.Context, query domain.BureauQuery) (domain.BureauReport, bool, error) {
			if query.CustomerID != "slow" {
				return domain.BureauReport{}, false, nil
			}
			time.Sleep(fixture.Deadline + 400*time.Millisecond)
			return domain.BureauReport{}, true, errors.New("too late")
		}}, "past the 30ms deadline"},
		"a malformed answer is passed on": {conforming{answer("garbage", domain.BureauReport{DefaultsLast24Months: -3}, nil)},
			"a malformed or partial answer must be an error"},
		"a cancelled context is not honoured": {conforming{func(ctx context.Context, query domain.BureauQuery) (domain.BureauReport, bool, error) {
			return fixture.Want, query.CustomerID == "known" && ctx.Err() != nil, nil
		}}, "must fail with the context's error when the context is cancelled"},
		"a cancelled context is answered slowly": {conforming{func(ctx context.Context, query domain.BureauQuery) (domain.BureauReport, bool, error) {
			if query.CustomerID == "known" && ctx.Err() != nil {
				time.Sleep(400 * time.Millisecond)
				return domain.BureauReport{}, true, ctx.Err()
			}
			return domain.BureauReport{}, false, nil
		}}, "Lookup of a cancelled context took"},
		"the subject's id is logged": {conforming{func(_ context.Context, query domain.BureauQuery) (domain.BureauReport, bool, error) {
			slog.Info("bureau lookup", "subject", query.CustomerID)
			return domain.BureauReport{}, false, nil
		}}, `names "known"`},
	} {
		t.Run(name, func(t *testing.T) {
			got := violations(tc.b, fixture)
			assert.Contains(t, got, tc.want)
		})
	}
}

func TestACorruptFixtureIsReportedBeforeAnythingIsCalled(t *testing.T) {
	calls := 0
	b := conforming{func(context.Context, domain.BureauQuery) (domain.BureauReport, bool, error) {
		calls++
		return domain.BureauReport{}, false, nil
	}}
	bad := fixture
	bad.Known.Currency = ""
	bad.Slow = bad.Unknown
	bad.Deadline = 0

	got := violations(b, bad)

	assert.Contains(t, got, "fixture: Known needs a customer id and a currency")
	assert.Contains(t, got, "fixture: Slow repeats the customer id of another subject")
	assert.Contains(t, got, "fixture: Deadline must be positive")
	assert.Zero(t, calls)
}

type recorder struct{ errs []string }

func (r *recorder) Helper()        {}
func (r *recorder) Error(a ...any) { r.errs = append(r.errs, fmt.Sprint(a...)) }

func TestRunReportsEveryViolation(t *testing.T) {
	r := &recorder{}
	bureaucontract.Run(r, conforming{answer("down", domain.BureauReport{Currency: "EUR"}, nil)}, fixture)
	require.Len(t, r.errs, 1)
	assert.Contains(t, r.errs[0], "an unreachable provider must be an error")
}
