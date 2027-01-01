package privacy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	kit "tmf/pkg/erasure"
	"tmf/services/customer-management/internal/domain"
)

// ReplayUser is the audit identity of a replayed erasure.
const ReplayUser = "erasure-replay"

// lostKeyID and lostKeyVersion fill the id_encrypted and key_version columns of a request restored
// without ERASURE_LEDGER_KEY: nothing can be sealed, and a restored request is already deleted, so
// nothing ever opens it.
const (
	lostKeyID      = "ledger-key-lost"
	lostKeyVersion = "none"
)

// ReplayRequest re-erases one journaled request after a restore (PERSONAL_DATA.md 4.11 item 4), in one
// transaction and idempotently: it deletes the customer when the restored database has it again
// (redacting the audit copies and scrubbing the outbox, as the original erase did), puts the ledger
// row back as `deleted` with no confirmation and publishes evt.customer.deleted, so every consumer
// re-erases, re-writes its tombstone and confirms. It returns the ledger row's request id.
//
// A customer created again with the same id after the request (its created_at is later than the
// request's requested_at) is a new person's record, not the erased one: it is left alone, nothing is
// published or restored, the failure is logged at error level for the operator and the returned id is
// empty (callers skip it). Without the ledger key the request time is unknown and no customer is skipped.
func (s *Service) ReplayRequest(ctx context.Context, req kit.Request) (string, error) {
	sealed, version, err := s.keys.SealID(req.RequestID, req.CustomerID)
	if errors.Is(err, kit.ErrNoLedgerKey) {
		sealed, version, err = lostKeyID, lostKeyVersion, nil
	}
	if err != nil {
		return "", err
	}
	var rowID string
	err = s.tm.RunInTransaction(withUser(ctx, ReplayUser), func(ctx context.Context) error {
		if cust, err := s.repo.GetCustomer(ctx, req.CustomerID); err == nil && cust.CreatedAt.After(req.RequestedAt) {
			slog.Error("erasure replay skipped: the customer was created again after the erasure request, check that it is not the erased person's record",
				"request_id", req.RequestID, "customer_ref", req.CustomerRef, "created_at", cust.CreatedAt, "requested_at", req.RequestedAt)
			return nil
		} else if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return err
		}
		if err := s.repo.DeleteCustomer(ctx, req.CustomerID); err != nil && !errors.Is(err, domain.ErrNotFound) {
			return fmt.Errorf("failed to delete customer: %w", err)
		}
		if _, err := s.store.RedactAudit(ctx, req.CustomerID, kit.NewTombstoneID()); err != nil {
			return err
		}
		if err := s.publishDeleted(ctx, req.CustomerID); err != nil {
			return err
		}
		var err error
		rowID, err = s.store.Restore(ctx, domain.ErasureRequest{
			RequestID: req.RequestID, CustomerRef: req.CustomerRef, IDEncrypted: sealed, KeyVersion: version,
			RequestedBy: domain.RequesterSystem, RequestedAt: req.RequestedAt, ExpectedServices: s.cfg.ExpectedServices,
		})
		return err
	})
	if err != nil {
		return "", err
	}
	return rowID, nil
}

// ReplayAll replays every request of the set (the voided and rejected ones are the reader's to skip
// and alert on). It stops at the first error: the replay must not report success with an entry undone.
func (s *Service) ReplayAll(ctx context.Context, set *kit.ReplaySet) ([]string, error) {
	var ids []string
	for _, req := range set.Requests {
		id, err := s.ReplayRequest(ctx, req)
		if err != nil {
			return ids, fmt.Errorf("replay request %s: %w", req.RequestID, err)
		}
		if id == "" {
			continue // skipped: the customer was created again after the request
		}
		slog.Info("erasure replayed", "request_id", id, "customer_ref", req.CustomerRef)
		ids = append(ids, id)
	}
	return ids, nil
}

// WaitComplete polls the ledger until every request is `completed` (every expected service
// confirmed) and returns the ones still waiting when ctx ends.
func (s *Service) WaitComplete(ctx context.Context, requestIDs []string, poll time.Duration) ([]string, error) {
	waiting := append([]string(nil), requestIDs...)
	for {
		var still []string
		for _, id := range waiting {
			req, err := s.store.Get(ctx, id)
			if err != nil {
				return waiting, err
			}
			if req.State != domain.ErasureCompleted {
				still = append(still, id)
			}
		}
		waiting = still
		if len(waiting) == 0 {
			return nil, nil
		}
		select {
		case <-ctx.Done():
			return waiting, ctx.Err()
		case <-time.After(poll):
		}
	}
}

// ParseJournalKey splits an object key requests/<customer_ref>/<request_id> (or voids/...).
func ParseJournalKey(prefix, key string) (customerRef, requestID string, ok bool) {
	rest, found := strings.CutPrefix(key, prefix)
	if !found {
		return "", "", false
	}
	customerRef, requestID, found = strings.Cut(rest, "/")
	if !found || customerRef == "" || requestID == "" || strings.Contains(requestID, "/") {
		return "", "", false
	}
	return customerRef, requestID, true
}

// customerIDPage is how many customer ids one page of the ref fallback reads.
const customerIDPage = 500

// ReplayWithoutLedgerKey is the fallback when ERASURE_LEDGER_KEY is lost (PERSONAL_DATA.md 4.11
// item 5): the entries cannot be decrypted or verified, but customer_ref is a deterministic HMAC, so
// it recomputes the ref of every customer of the restored database and re-erases the ones a request
// key names. Object keys are unsigned without the ledger key: a voided request (a voids/ key exists)
// is skipped, the cautious side, and listed so the operator can check it by hand. Only customers the
// restored database holds can match: customers erased before the backup are reached only through
// the other services' restored databases, which is why losing the key is an incident. The refs that
// matched nothing are returned (unmatched) so the operator can hand them to those services.
func (s *Service) ReplayWithoutLedgerKey(ctx context.Context, store kit.ObjectReader) (replayed, skipped, unmatched []string, err error) {
	voidKeys, err := store.List(ctx, kit.VoidPrefix)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("erasure journal: list voids: %w", err)
	}
	voided := map[string]bool{}
	for _, k := range voidKeys {
		if ref, id, ok := ParseJournalKey(kit.VoidPrefix, k); ok {
			voided[ref+"/"+id] = true
		}
	}
	requestKeys, err := store.List(ctx, kit.RequestPrefix)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("erasure journal: list requests: %w", err)
	}
	wanted := map[string]string{} // customer_ref -> request id
	for _, k := range requestKeys {
		ref, id, ok := ParseJournalKey(kit.RequestPrefix, k)
		switch {
		case !ok:
			slog.Error("erasure journal: object ignored, key is not requests/<customer_ref>/<request_id>", "key", k)
		case voided[ref+"/"+id]:
			skipped = append(skipped, id)
		default:
			wanted[ref] = id
		}
	}
	after := ""
	for {
		ids, err := s.store.CustomerIDs(ctx, after, customerIDPage)
		if err != nil {
			return replayed, skipped, nil, err
		}
		for _, id := range ids {
			ref := s.keys.CustomerRef(id)
			requestID, hit := wanted[ref]
			if !hit {
				continue
			}
			delete(wanted, ref)
			row, err := s.ReplayRequest(ctx, kit.Request{RequestID: requestID, CustomerRef: ref, CustomerID: id, RequestedAt: s.now()})
			if err != nil {
				return replayed, skipped, nil, fmt.Errorf("replay request %s: %w", requestID, err)
			}
			if row != "" {
				replayed = append(replayed, row)
			}
		}
		if len(ids) < customerIDPage {
			return replayed, skipped, sortedRefs(wanted), nil
		}
		after = ids[len(ids)-1]
	}
}

// sortedRefs lists the customer_refs of the journal requests that matched no restored customer, in
// order. They are HMACs, never ids: the erasures made before the newest backup, which only the other
// services' restored databases can still hold (each one matches them against its own customers).
func sortedRefs(wanted map[string]string) []string {
	refs := make([]string, 0, len(wanted))
	for ref := range wanted {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	return refs
}
