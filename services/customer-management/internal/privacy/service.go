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

	"tmf/pkg/audituser"
	kit "tmf/pkg/erasure"
	"tmf/services/customer-management/internal/domain"
)

// EvtCustomerDeleted is the event that means "erase this customer from every service".
const EvtCustomerDeleted = "evt.customer.deleted"

// CmdPartyInitiateDeletion is the command that starts the deletion of a person after the erasure of
// their last customer. It is written to the outbox in the erase transaction, so it exists exactly
// when the delete committed; the relay publishes it to the customer.events exchange, which
// scripts/rabbitmq/definitions.json binds to party-management's command queue. It carries only the
// party id and no user token: party-management accepts it unauthenticated like the saga commands and
// runs the same pre-check as cmd.party.delete.
const CmdPartyInitiateDeletion = "cmd.party.initiate_deletion"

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
	// SystemUser is the audit identity of every write of the erase path (default
	// system.customer-management): the acting user of a self-service erasure is the data subject.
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
	if cfg.SystemUser == "" {
		cfg.SystemUser = audituser.SystemUser("customer-management")
	}
	return &Service{
		cfg: cfg, keys: keys, journal: journal, store: store, runner: runner, tm: tm, repo: repo, events: events,
		now: func() time.Time { return time.Now().UTC() }, newID: uuid.NewString,
	}
}

// Record is steps (a) of PERSONAL_DATA.md 4.11 item 2: after authentication and authorisation (done
// by the caller), check that the customer exists and record the intent in the completion ledger in
// one transaction. A request that fails the check writes nothing, so it never reaches the journal. A
// committed request of the same customer is reused; a deleted one is not (a customer created again
// with the same id gets a new request). A customer that no longer exists but whose delete committed
// answers with that request, so a redelivered command is idempotent. It returns the request id.
//
// actor is the acting user: it is reduced to a requester kind (RequesterKind) and never stored, and
// every write runs as the service's system user, not as the actor.
func (s *Service) Record(ctx context.Context, customerID, actor string) (string, error) {
	if err := kit.ValidateCustomerID(customerID); err != nil {
		return "", fmt.Errorf("%w: %w", domain.ErrInvalidPayload, err)
	}
	ctx = withUser(ctx, s.cfg.SystemUser)
	ref := s.keys.CustomerRef(customerID)
	var requestID string
	err := s.tm.RunInTransaction(ctx, func(ctx context.Context) error {
		// The lock is shared with the delete transaction: the customer is checked under it, so a
		// delete that commits first is seen (the reply is that request) and none commits in between.
		if err := s.store.LockCustomer(ctx, ref); err != nil {
			return err
		}
		if _, err := s.repo.GetCustomer(ctx, customerID); err != nil {
			if !errors.Is(err, domain.ErrNotFound) {
				return err
			}
			erased, findErr := s.store.FindErased(ctx, ref)
			if findErr == nil {
				requestID = erased.RequestID // a redelivery: the delete committed, the reply was lost
				return nil
			}
			if !errors.Is(findErr, domain.ErrNotFound) {
				return findErr
			}
			return err // domain.ErrNotFound: nothing is recorded
		}
		id := s.newID()
		sealed, version, err := s.keys.SealID(id, customerID)
		if err != nil {
			return err
		}
		stored, created, err := s.store.RecordIntent(ctx, domain.ErasureRequest{
			RequestID: id, CustomerRef: ref, IDEncrypted: sealed, KeyVersion: version,
			RequestedBy: RequesterKind(actor, customerID), RequestedAt: s.now(), ExpectedServices: s.cfg.ExpectedServices,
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

// RequesterKind reduces the acting user to the kind the ledger keeps: self when the actor is the
// customer, system for a service (no actor, or a system.<service> identity), staff for any other
// authenticated user. A subject whose token subject differs from the customer id reads as staff: the
// ledger is no evidence of who asked, only of which kind of caller did.
func RequesterKind(actor, customerID string) string {
	switch {
	case actor == "" || strings.HasPrefix(actor, "system."):
		return domain.RequesterSystem
	case actor == customerID:
		return domain.RequesterSelf
	default:
		return domain.RequesterStaff
	}
}

// Process is steps (b) and (c): append the request to the journal (confirmed, idempotent), then delete
// through the guard, which re-reads the state under the row lock. It is driven by the caller and again
// by the retry worker, so an error is only a reason to retry later, except a refusal that will not go
// away, which voids the request. A request already deleted, completed or voided is a success.
//
// Every write of Process, the failed-attempt record included, runs as the service's system user
// whoever asked: the context's user may be the data subject, whose id must not be written into an
// audit row of the erasure. The switch is the first statement, before any step that can write.
func (s *Service) Process(ctx context.Context, requestID string) error {
	ctx = withUser(ctx, s.cfg.SystemUser)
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
	// An erasure that a party deletion caused (requested_by system: the party event, the retry worker)
	// never starts one: the person is already gone or going.
	startParty := req.RequestedBy != domain.RequesterSystem
	err = kit.GuardedDelete(ctx, s.runner, req.RequestID, func(ctx context.Context) error {
		return s.erase(ctx, customerID, startParty)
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
// outbox rows (and their identity headers) and the evt.customer.deleted that tells every service to erase.
// When startParty is set and the customer had a party, the party is locked first and, once the customer
// is gone, the person is erased as well if no other customer is left (startPartyDeletion).
func (s *Service) erase(ctx context.Context, customerID string, startParty bool) error {
	if err := s.store.LockCustomer(ctx, s.keys.CustomerRef(customerID)); err != nil {
		return err
	}
	partyID, err := s.lockPartyOf(ctx, customerID, startParty)
	if err != nil {
		return err
	}
	if err := s.repo.DeleteCustomer(ctx, customerID); err != nil {
		return fmt.Errorf("failed to delete customer: %w", err)
	}
	if _, err := s.store.RedactAudit(ctx, customerID, kit.NewTombstoneID()); err != nil {
		return err
	}
	if err := s.publishDeleted(ctx, customerID); err != nil {
		return err
	}
	return s.startPartyDeletion(ctx, partyID)
}

// lockPartyOf returns the party of the customer and takes its lock, or "" when the erasure must not
// start a party deletion (startParty is false) or the customer has no party. The lock is taken before
// the delete: two erasures of customers of one person run one after the other from here to commit.
func (s *Service) lockPartyOf(ctx context.Context, customerID string, startParty bool) (string, error) {
	if !startParty {
		return "", nil
	}
	c, err := s.repo.GetCustomer(ctx, customerID)
	if err != nil {
		return "", err // domain.ErrNotFound reaches Process, which voids the request
	}
	if c.PartyID == "" {
		return "", nil
	}
	if err := s.store.LockParty(ctx, c.PartyID); err != nil {
		return "", err
	}
	return c.PartyID, nil
}

// startPartyDeletion queues CmdPartyInitiateDeletion when no other customer of the person keeps it
// (domain.CustomerStatus.KeepsParty: one that is neither Closed nor Suspended). It runs
// in the erase transaction under the party lock, after the customer's delete: the customers it counts
// are those that exist once this delete and every earlier committed one are applied, so of two
// concurrent last erasures exactly one (the later to commit) finds none, and the command is atomic with
// the delete. A customer created for the person after the commit is caught by the pre-check of
// cmd.party.delete and by customer-management's evt.party.deletion_initiated check.
func (s *Service) startPartyDeletion(ctx context.Context, partyID string) error {
	if partyID == "" {
		return nil
	}
	left, err := s.repo.SearchCustomers(ctx, map[string]any{"party_id": partyID})
	if err != nil {
		return fmt.Errorf("failed to count the other customers of the party: %w", err)
	}
	for _, c := range left {
		if c.Status.KeepsParty() {
			return nil
		}
	}
	// The row carries no user header: the outbox stores the context's user, and a customer's erasure
	// leaves no user header in any outbox row (PERSONAL_DATA.md 4.9). party-management audits the
	// command as the service that sent it.
	if err := s.events.Publish(context.WithValue(ctx, domain.UserContextKey, nil), CmdPartyInitiateDeletion, map[string]string{"id": partyID}); err != nil {
		return fmt.Errorf("failed to queue the party deletion: %w", err)
	}
	slog.Info("party deletion queued: the erased customer was the last of the person")
	return nil
}

// publishDeleted queues evt.customer.deleted, then strips the acting user's headers from every outbox
// row that names the customer (the new row included) and scrubs the rows' payloads. The strip runs
// first: the scrub replaces the payload the rows are found by.
func (s *Service) publishDeleted(ctx context.Context, customerID string) error {
	if err := s.events.Publish(ctx, EvtCustomerDeleted, map[string]string{"id": customerID}); err != nil {
		return fmt.Errorf("failed to publish delete event: %w", err)
	}
	if _, err := s.store.StripOutboxIdentity(ctx, customerID); err != nil {
		return err
	}
	if _, err := s.store.ScrubOutbox(ctx, customerID, s.cfg.OutboxRetention); err != nil {
		return err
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
	case strings.EqualFold(strings.TrimSpace(operator), strings.TrimSpace(approver)):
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
// TransactionManager), replacing the context's own: the callers pass the system user or an operator,
// never the user the request arrived with (the data subject, for a self-service erasure).
func withUser(ctx context.Context, user string) context.Context {
	return context.WithValue(ctx, domain.UserContextKey, user)
}
