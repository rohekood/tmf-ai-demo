package usecase

import (
	"context"
	"log/slog"

	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/core/ports"
)

// cyclePage is how many billing accounts one read of the cycle takes.
const cyclePage = 100

// WithBillCycle sets the store of the periodic bill run (RunCycle needs it) and the day of the
// month on which the bill of the month that ended is made (domain.DefaultCycleDay by default).
func (s *Service) WithBillCycle(repo ports.CycleRepository, day int) *Service {
	s.cycle, s.cycleDay = repo, day
	return s
}

// RunCycle is one pass of the periodic bill run (TMF678: the bill of each billing account for the
// billing period that ended, made on the bill cycle's date). From the cycle day of a month on it runs
// RunBill, for the month before, for every billing account that has no cycle run for that month
// yet: the accounts are read from this service's own records (see ports.CycleRepository), so no
// other service is asked which accounts have charges. Before the cycle day it does nothing.
//
// It is safe to run on every replica at any time: RunBill is idempotent per account and period and
// serialised per account, so a second replica, or a re-run, bills nothing more (it finds the
// bills, or finds the charges billed). A run that fails is logged and counted and leaves the
// account without a cycle run, so the next pass tries it again; it never stops the other accounts.
// Only a failure to list the accounts is an error. The pass stops, without an error, when ctx ends.
func (s *Service) RunCycle(ctx context.Context) (domain.CycleResult, error) {
	res := domain.CycleResult{}
	res.Period, res.Due = domain.CyclePeriod(s.now(), s.cycleDay)
	if !res.Due {
		return res, nil
	}
	after := ""
	for ctx.Err() == nil {
		accounts, err := s.cycle.CycleAccounts(ctx, res.Period, after, cyclePage)
		if err != nil {
			return res, err
		}
		for _, id := range accounts {
			if ctx.Err() != nil {
				return res, nil
			}
			res.Accounts++
			res.Bills += s.cycleAccount(ctx, id, res.Period, &res.Failed, &res.Deferred)
		}
		if len(accounts) < cyclePage {
			break
		}
		after = accounts[len(accounts)-1]
	}
	return res, nil
}

// cycleAccount runs the bill run of one account for the period and records it as done; it adds
// to failed when the run or the record fails, and returns the bills the run made. A run with a
// charge held for a transient reason (domain.HeldTransient) is not recorded, because a record means
// the account is done for the period: it adds to deferred and the next pass runs it again.
func (s *Service) cycleAccount(ctx context.Context, id, period string, failed, deferred *int) int {
	run, err := s.RunBill(ctx, id, period)
	if err != nil {
		*failed++
		slog.ErrorContext(ctx, "periodic bill run failed: the account is tried again by the next pass", "billingAccountId", id, "period", period, "error", err)
		return 0
	}
	made := 0
	if run.State == domain.RunCreated {
		made = len(run.Bills)
	}
	for _, h := range run.Held {
		if domain.HeldTransient(h.Reason) {
			*deferred++
			slog.InfoContext(ctx, "periodic bill run has charges held for now: the account is run again by the next pass", "billingAccountId", id, "period", period, "chargeId", h.ChargeID, "reason", h.Reason)
			return made
		}
	}
	err = s.tm.Run(ctx, func(ctx context.Context) error {
		return s.cycle.RecordCycleRun(ctx, id, period, run.State, made, s.now())
	})
	if err != nil {
		*failed++
		slog.ErrorContext(ctx, "periodic bill run not recorded: the account is asked again by the next pass", "billingAccountId", id, "period", period, "error", err)
	}
	return made
}
