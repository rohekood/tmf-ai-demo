// Package standin is the stand-in credit bureau: a test double for tests and staging, never for
// production. It answers from Credit Check's own credit-history store (the defaults and arrears
// rows the platform operator writes), which is what the service did before the bureau was a port.
// It has test settings, lists of subjects the "bureau" cannot answer for or answers slowly for, so
// an outage and a timeout can be driven in a compose smoke run.
package standin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
)

// ErrUnavailable is what the stand-in answers for a subject listed as unavailable: the outage the
// contract calls "unreachable".
var ErrUnavailable = errors.New("stand-in credit bureau: provider unavailable")

// DefaultSlowDelay is how long a slow subject's answer takes when Options.Delay is not set:
// longer than any deadline the service sets.
const DefaultSlowDelay = time.Minute

// Options are the stand-in's test settings. The zero value answers every subject at once.
type Options struct {
	// UnavailableIDs lists customer ids the stand-in fails for, as an unreachable bureau would.
	UnavailableIDs []string
	// SlowIDs lists customer ids whose answer takes Delay (ended early by the context), so a
	// deadline can be exercised.
	SlowIDs []string
	// Delay is how long a slow subject's answer takes; zero is DefaultSlowDelay.
	Delay time.Duration
}

// StandIn implements ports.Bureau over a history store.
type StandIn struct {
	history     ports.HistoryStore
	unavailable map[string]struct{}
	slow        map[string]struct{}
	delay       time.Duration
}

// New returns the stand-in bureau reading history. Blank ids in the option lists are ignored.
func New(history ports.HistoryStore, o Options) *StandIn {
	s := &StandIn{history: history, unavailable: idSet(o.UnavailableIDs), slow: idSet(o.SlowIDs), delay: o.Delay}
	if s.delay <= 0 {
		s.delay = DefaultSlowDelay
	}
	return s
}

func idSet(ids []string) map[string]struct{} {
	set := map[string]struct{}{}
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			set[id] = struct{}{}
		}
	}
	return set
}

// Lookup implements ports.Bureau. The history has no currency: its arrears are in the currency of
// the customer's market, so the stand-in reports them in the asked currency, as the service always
// scored them. The report is validated before it is returned.
func (s *StandIn) Lookup(ctx context.Context, q domain.BureauQuery) (domain.BureauReport, error) {
	if _, slow := s.slow[q.CustomerID]; slow {
		timer := time.NewTimer(s.delay)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return domain.BureauReport{}, ctx.Err()
		}
	}
	if err := ctx.Err(); err != nil {
		return domain.BureauReport{}, err
	}
	if _, down := s.unavailable[q.CustomerID]; down {
		return domain.BureauReport{}, ErrUnavailable
	}
	h, err := s.history.Find(ctx, q.CustomerID)
	if err != nil {
		return domain.BureauReport{}, fmt.Errorf("stand-in credit bureau: read the history: %w", err)
	}
	report := domain.BureauReport{DefaultsLast24Months: h.DefaultsLast24Months, ArrearsAmount: h.ArrearsAmount, Currency: q.Currency}
	if err := report.Validate(q); err != nil {
		return domain.BureauReport{}, err
	}
	return report, nil
}
