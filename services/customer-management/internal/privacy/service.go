// Package privacy carries out GDPR erasure requests for Customer Management, the publisher side of
// the erasure contract (docs/architecture/PERSONAL_DATA.md 4.8 to 4.11): it records the intent in the
// completion ledger, appends the request to the erasure journal outside Postgres, deletes the
// customer (redacting the audit copies and scrubbing the outbox in the same transaction) and tracks
// the confirmations of the other services. It builds on the shared kit tmf/pkg/erasure.
package privacy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	kit "tmf/pkg/erasure"
	"tmf/services/customer-management/internal/domain"
)

// EvtCustomerDeleted is the event that means "erase this customer from every service".
const EvtCustomerDeleted = "evt.customer.deleted"

// DefaultReportAfter is when an erasure that is not complete counts as overdue and alerts
// (decided by the owner on 2026-12-28; a data subject must be answered within one month).
const DefaultReportAfter = 72 * time.Hour

// Journal is the append side of the erasure journal (*erasure.Writer).
type Journal interface {
	AppendRequest(ctx context.Context, requestID, customerID string) (kit.RequestEntry, error)
	AppendVoid(ctx context.Context, requestID, customerRef, reason, voidedBy string) (kit.VoidEntry, error)
}

// Config is what the service needs besides its collaborators.
type Config struct {
	// ExpectedServices are the services whose confirmation completes a request
	// (ERASURE_EXPECTED_SERVICES), so a consumer that never confirms stays visible.
	ExpectedServices []string
	// OutboxRetention is how long the pruner keeps PUBLISHED outbox rows; younger ones are scrubbed.
	OutboxRetention time.Duration
	// SystemUser is the audit identity of an erasure that carries no user (the retry worker).
	SystemUser string
}

// Service runs erasures. All its writes run in one transaction of the TransactionManager.
type Service struct {
	cfg     Config
	keys    *kit.Keys
	journal Journal
	store   domain.ErasureStore
	runner  kit.TxRunner
	tm      domain.TransactionManager
	repo    domain.Repository
	events  domain.EventPublisher
	now     func() time.Time
	newID   func() string
}

// New builds the service. runner is the kit's transaction runner over the same database as tm.
func New(cfg Config, keys *kit.Keys, journal Journal, store domain.ErasureStore, runner kit.TxRunner,
	tm domain.TransactionManager, repo domain.Repository, events domain.EventPublisher) *Service {
	return &Service{
		cfg: cfg, keys: keys, journal: journal, store: store, runner: runner, tm: tm, repo: repo, events: events,
		now: func() time.Time { return time.Now().UTC() }, newID: uuid.NewString,
	}
}

// Record is steps (a) of PERSONAL_DATA.md 4.11 item 2: after authentication and authorisation (done
// by the caller), check that the customer exists and record the intent in the completion ledger in
// one transaction. A request that fails the check writes nothing, so it never reaches the journal. An
// open request of the same customer is reused. It returns the request id.
func (s *Service) Record(ctx context.Context, customerID, requestedBy string) (string, error) {
	if err := kit.ValidateCustomerID(customerID); err != nil {
		return "", fmt.Errorf("%w: %w", domain.ErrInvalidPayload, err)
	}
	if _, err := s.repo.GetCustomer(ctx, customerID); err != nil {
		return "", err // domain.ErrNotFound: nothing is recorded
	}
	var requestID string
	err := s.tm.RunInTransaction(ctx, func(ctx context.Context) error {
		id := s.newID()
		sealed, version, err := s.keys.SealID(id, customerID)
		if err != nil {
			return err
		}
		stored, created, err := s.store.RecordIntent(ctx, domain.ErasureRequest{
			RequestID: id, CustomerRef: s.keys.CustomerRef(customerID), IDEncrypted: sealed, KeyVersion: version,
			RequestedBy: requestedBy, RequestedAt: s.now(), ExpectedServices: s.cfg.ExpectedServices,
		})
		if err != nil {
			return err
		}
		requestID = stored.RequestID
		if created {
			slog.Info("erasure intent recorded", "request_id", requestID, "customer_ref", stored.CustomerRef)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return requestID, nil
}

// Process is steps (b) and (c): append the request to the journal (confirmed, idempotent), then delete
// through the guard, which re-reads the state under the row lock. It is driven by the caller and again
// by the retry worker, so an error is only a reason to retry later, except a refusal that will not go
// away, which voids the request. A request already deleted, completed or voided is a success.
func (s *Service) Process(ctx context.Context, requestID string) error {
	req, err := s.store.Get(ctx, requestID)
	if err != nil {
		return err
	}
	if req.State != domain.ErasureCommitted {
		return nil
	}
	customerID, err := s.keys.OpenID(req.RequestID, req.CustomerRef, req.KeyVersion, req.IDEncrypted)
	if err != nil {
		return s.attemptFailed(ctx, req, fmt.Errorf("the ledger id does not open: %w", err))
	}
	if _, err := s.journal.AppendRequest(ctx, req.RequestID, customerID); err != nil {
		return s.attemptFailed(ctx, req, err)
	}
	ctx = withUser(ctx, req.RequestedBy)
	err = kit.GuardedDelete(ctx, s.runner, req.RequestID, func(ctx context.Context) error {
		return s.erase(ctx, customerID)
	})
	switch {
	case err == nil, errors.Is(err, kit.ErrRequestVoided), errors.Is(err, kit.ErrAlreadyDeleted):
		return nil
	case errors.Is(err, domain.ErrNotFound):
		// The customer is gone (another request deleted it first): a refusal that will not go away.
		return s.voidRefused(ctx, req, "the customer no longer exists")
	default:
		return s.attemptFailed(ctx, req, err)
	}
}

// erase is the delete transaction: the customer (its child rows cascade), the redaction of its audit
// copies (after the data change, so the rows the delete just wrote are covered), the scrub of its own
// outbox rows and the evt.customer.deleted that tells every service to erase.
func (s *Service) erase(ctx context.Context, customerID string) error {
	if err := s.repo.DeleteCustomer(ctx, customerID); err != nil {
		return fmt.Errorf("failed to delete customer: %w", err)
	}
	if _, err := s.store.RedactAudit(ctx, customerID, kit.NewTombstoneID()); err != nil {
		return err
	}
	if _, err := s.store.ScrubOutbox(ctx, customerID, s.cfg.OutboxRetention); err != nil {
		return err
	}
	if err := s.events.Publish(ctx, EvtCustomerDeleted, map[string]string{"id": customerID}); err != nil {
		return fmt.Errorf("failed to publish delete event: %w", err)
	}
	return nil
}

// voidRefused appends a signed void entry and marks the request voided (never for a transient failure).
func (s *Service) voidRefused(ctx context.Context, req *domain.ErasureRequest, reason string) error {
	err := s.voidRequest(ctx, req, reason, s.cfg.SystemUser, "")
	switch {
	case err == nil:
		slog.Warn("erasure request voided", "request_id", req.RequestID, "reason", reason)
		return nil
	case errors.Is(err, kit.ErrRequestVoided), errors.Is(err, kit.ErrDeleteCommitted):
		return nil // voided already, or the delete committed meanwhile: nothing left to refuse
	default:
		return s.attemptFailed(ctx, req, err)
	}
}

// voidRequest is the guarded void: the void entry is appended and the request marked voided under the
// same row lock that refuses once the delete committed.
func (s *Service) voidRequest(ctx context.Context, req *domain.ErasureRequest, reason, voidedBy, approvedBy string) error {
	ctx = withUser(ctx, voidedBy)
	return kit.GuardedVoid(ctx, s.runner, req.RequestID, func(ctx context.Context) error {
		if _, err := s.journal.AppendVoid(ctx, req.RequestID, req.CustomerRef, reason, voidedBy); err != nil {
			return err
		}
		return s.store.RecordVoid(ctx, req.RequestID, reason, voidedBy, approvedBy)
	})
}

// attemptFailed keeps the reason on the ledger row (it stays pending and raises the 72 hour alert) and
// returns the cause so the caller or the worker retries.
func (s *Service) attemptFailed(ctx context.Context, req *domain.ErasureRequest, cause error) error {
	slog.Error("erasure attempt failed", "request_id", req.RequestID, "error", cause)
	if err := s.tm.RunInTransaction(ctx, func(ctx context.Context) error {
		return s.store.RecordAttempt(ctx, req.RequestID, cause)
	}); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

// ErrSameApprover is returned by Void when the operator approves their own void.
var ErrSameApprover = errors.New("a void needs a second approver other than the operator")

// Void is the operator's erasure-void command: a named reason and a second approver, the same signed
// entry and guard as the automatic void, audited under the operator's id. It refuses once the delete
// has committed (kit.ErrDeleteCommitted).
func (s *Service) Void(ctx context.Context, requestID, reason, operator, approver string) error {
	switch {
	case isBlank(reason):
		return errors.New("a void needs a reason")
	case isBlank(operator) || isBlank(approver):
		return errors.New("a void needs the operator and a second approver")
	case operator == approver:
		return ErrSameApprover
	}
	req, err := s.store.Get(ctx, requestID)
	if err != nil {
		return err
	}
	return s.voidRequest(ctx, req, reason, operator, approver)
}

func isBlank(s string) bool { return strings.TrimSpace(s) == "" }

// withUser sets the audit user of the transactions that follow (domain.UserContextKey, read by the
// TransactionManager), keeping the context's own when the request has none.
func withUser(ctx context.Context, user string) context.Context {
	if user == "" {
		return ctx
	}
	return context.WithValue(ctx, domain.UserContextKey, user)
}
