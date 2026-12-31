// Package usecase implements the billing account and payment use cases.
package usecase

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"tmf/services/account-payment/internal/core/domain"
	"tmf/services/account-payment/internal/core/ports"
)

type useCase struct {
	repo           ports.Repository
	gateway        ports.Gateway
	now            func() time.Time
	gatewayTimeout time.Duration
}

// DefaultGatewayTimeout is how long one call to the payment gateway may take
// (docs/interfaces/external/payment-gateway.md s.5: 10 seconds, below the 30-second message
// timeout the consumers set). Every call is made inside the payment lock's database transaction,
// which holds an advisory lock and a connection for as long as the call runs, so each is bounded.
const DefaultGatewayTimeout = 10 * time.Second

// Option configures New.
type Option func(*useCase)

// WithGatewayTimeout sets the deadline of each Capture, Void and Refund call (DefaultGatewayTimeout
// when unset or not positive). A call cut off by it fails like any gateway error: nothing is
// stored, the transaction rolls back and the caller retries with the same key.
func WithGatewayTimeout(d time.Duration) Option {
	return func(u *useCase) {
		if d > 0 {
			u.gatewayTimeout = d
		}
	}
}

// New returns the use cases over their repository and payment gateway.
func New(repo ports.Repository, gateway ports.Gateway, opts ...Option) ports.UseCase {
	u := &useCase{repo: repo, gateway: gateway, now: time.Now, gatewayTimeout: DefaultGatewayTimeout}
	for _, o := range opts {
		o(u)
	}
	return u
}

// gatewayCtx bounds one gateway call; the caller defers the cancel.
func (u *useCase) gatewayCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, u.gatewayTimeout)
}

func (u *useCase) CreateAccount(ctx context.Context, customerID, name, description string) (domain.Account, error) {
	a, err := domain.NewAccount(customerID, name, description, u.now())
	if err != nil {
		return domain.Account{}, err
	}
	return u.store(ctx, a)
}

func (u *useCase) store(ctx context.Context, a domain.Account) (domain.Account, error) {
	if err := u.repo.CreateAccount(ctx, a); err != nil {
		return domain.Account{}, err
	}
	return a, nil
}

// EnsureAccount relies on the repository's unique customer id (CreateAccount stores one account
// per customer, whatever the number of concurrent callers), so it needs no lock of its own: the
// loser of a race, a redelivered event and an event after a POST all see domain.ErrAccountExists,
// which here is the goal reached, not a failure.
func (u *useCase) EnsureAccount(ctx context.Context, customerID, customerName string) (bool, error) {
	a, err := domain.NewAccount(customerID, domain.BillingAccountNameFor(customerName), "", u.now())
	if err != nil {
		return false, err
	}
	// Whatever name the event gave, the account's name is the service's: it follows the customer.
	a.NameDerived = true
	_, err = u.store(ctx, a)
	// An erased customer's late created event is acknowledged without writing: the ledger says the
	// account must not come back (PERSONAL_DATA.md 4.5).
	if errors.Is(err, domain.ErrAccountExists) || errors.Is(err, domain.ErrCustomerErased) {
		return false, nil
	}
	return err == nil, err
}

// SyncCustomer renames (only a derived name) and then sets the state, each as one conditional
// UPDATE in the repository, so a redelivery, two replicas and a rename racing a state change write
// only their own column and never undo each other.
func (u *useCase) SyncCustomer(ctx context.Context, customerID, customerName, customerStatus string) (bool, error) {
	customerID, err := domain.CleanCustomerID(customerID)
	if err != nil {
		return false, err
	}
	erased, err := u.repo.CustomerErased(ctx, customerID)
	if err != nil || erased {
		return false, err // a late event of an erased customer renames and reopens nothing
	}
	state := ""
	if strings.TrimSpace(customerStatus) != "" {
		if state, err = domain.AccountStateFor(customerStatus); err != nil {
			return false, err
		}
	}
	changed := false
	if name := domain.BillingAccountNameFor(customerName); name != "" {
		renamed, err := u.repo.RenameDerivedAccount(ctx, customerID, name, u.now())
		if err != nil {
			return false, err
		}
		changed = renamed
	}
	if state != "" {
		moved, err := u.repo.SetAccountState(ctx, customerID, state, u.now())
		if err != nil {
			return changed, err
		}
		changed = changed || moved
	}
	return changed, nil
}

func (u *useCase) GetAccount(ctx context.Context, id string) (domain.Account, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Account{}, domain.ErrNotFound
	}
	return u.repo.GetAccount(ctx, id)
}

func (u *useCase) ListAccounts(ctx context.Context, customerID string, offset, limit int) ([]domain.Account, error) {
	return u.repo.ListAccounts(ctx, customerID, offset, limit)
}

func (u *useCase) GetPayment(ctx context.Context, id string) (domain.Payment, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Payment{}, domain.ErrNotFound
	}
	return u.repo.GetPayment(ctx, id)
}

func (u *useCase) ListPayments(ctx context.Context, accountID string, offset, limit int) ([]domain.Payment, error) {
	if _, err := uuid.Parse(accountID); err != nil && accountID != "" {
		return []domain.Payment{}, nil // no account has that id, so it has no payments
	}
	return u.repo.ListPayments(ctx, accountID, offset, limit)
}

// CapturePayment serialises requests per (account, key) with the repository's lock, held around
// lookup, gateway call and save, so two concurrent first requests (on any replica) ask the gateway
// once: the second waits, then finds the stored payment and replays it. Under the lock the key is
// looked up first, so a retry never reaches the gateway; the gateway is asked only for a key not
// seen before, and the answer is stored whatever it is (a declined payment is a result too). A
// inactive or closed account takes no new charge (domain.ErrAccountNotActive). A gateway error stores nothing, so the next request with the same key asks the gateway again.
func (u *useCase) CapturePayment(ctx context.Context, req domain.CaptureRequest) (domain.Payment, bool, error) {
	if err := req.Validate(); err != nil {
		return domain.Payment{}, false, err
	}
	if _, err := uuid.Parse(req.AccountID); err != nil {
		return domain.Payment{}, false, domain.ErrUnknownAccount // no account has that id
	}

	var (
		p        domain.Payment
		replayed bool
	)
	err := u.repo.WithPaymentLock(ctx, req.AccountID, req.IdempotencyKey, func(ctx context.Context) error {
		var err error
		p, replayed, err = u.capture(ctx, req)
		return err
	})
	if err != nil {
		return domain.Payment{}, false, err
	}
	return p, replayed, nil
}

// capture is CapturePayment under the key's lock. A key that already captured is replayed even
// when the account has since become inactive or closed (it is the stored result, not a new
// charge); only a new charge needs an active account. The state is read here, under the key's
// lock, with the account row share-locked until the transaction ends, so a deletion that commits
// before the read is seen and one that arrives later waits until this capture has finished.
func (u *useCase) capture(ctx context.Context, req domain.CaptureRequest) (domain.Payment, bool, error) {
	existing, err := u.repo.GetPaymentByKey(ctx, req.AccountID, req.IdempotencyKey)
	if err == nil {
		return replay(existing, req)
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return domain.Payment{}, false, err
	}

	acc, err := u.repo.LockAccount(ctx, req.AccountID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return domain.Payment{}, false, domain.ErrUnknownAccount
		}
		return domain.Payment{}, false, err
	}
	if acc.State != domain.AccountActive {
		return domain.Payment{}, false, domain.ErrAccountNotActive
	}
	gctx, cancel := u.gatewayCtx(ctx)
	defer cancel()
	res, err := u.gateway.Capture(gctx, req)
	if err != nil {
		return domain.Payment{}, false, fmt.Errorf("payment gateway: %w", err)
	}
	p, created, err := u.repo.SavePayment(ctx, domain.NewPayment(req, res, u.now()))
	if err != nil {
		return domain.Payment{}, false, err
	}
	if created {
		return p, false, nil
	}
	return replay(p, req)
}

// replay returns the payment a key already captured when req is the same request, else
// domain.ErrKeyReused.
func replay(existing domain.Payment, req domain.CaptureRequest) (domain.Payment, bool, error) {
	if existing.RequestHash != req.Hash() {
		return domain.Payment{}, false, domain.ErrKeyReused
	}
	return existing, true, nil
}
