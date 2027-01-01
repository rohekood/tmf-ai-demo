package usecase

import (
	"context"
	"errors"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/account-payment/internal/adapter/gateway"
	"tmf/services/account-payment/internal/core/domain"
	"tmf/services/account-payment/internal/core/ports"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

var errBoom = errors.New("boom")

// fakeRepo is an in-memory ports.Repository whose failures can be injected per method.
type fakeRepo struct {
	mu       sync.Mutex
	accounts map[string]domain.Account
	payments map[string]domain.Payment
	consents map[string]domain.Consent
	fail     map[string]error
	// raceWith, when set, is stored under the same key just before SavePayment, simulating a
	// concurrent capture that won.
	raceWith *domain.Payment
	// commitErr, when set, makes WithPaymentLock lose what fn saved and fail, as a failed commit
	// of the lock's transaction does.
	commitErr error
	// afterLock, when set, runs once the lock is taken and before fn, as a concurrent change
	// that lands between a caller's earlier read and the lock would.
	afterLock func()
	// voids are the keys RecordVoid remembered.
	voids map[string]bool
	// outbox are the events SaveOutboxEvent stored, in order; a failed commit loses them with the
	// payments.
	outbox []outboxRow
	// erased are the customers of the tombstone ledger; CreateAccount refuses them.
	erased map[string]bool
	// lock, when set, makes WithPaymentLock mutually exclusive, as the database's advisory lock is
	// across replicas.
	lock *sync.Mutex
}

// outboxRow is an event stored in the fake outbox.
type outboxRow struct {
	key   string
	event any
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{accounts: map[string]domain.Account{}, payments: map[string]domain.Payment{}, consents: map[string]domain.Consent{}, fail: map[string]error{}, voids: map[string]bool{}}
}

func (r *fakeRepo) CustomerErased(_ context.Context, customerID string) (bool, error) {
	if err := r.fail["CustomerErased"]; err != nil {
		return false, err
	}
	return r.erased[customerID], nil
}

func (r *fakeRepo) CreateAccount(_ context.Context, a domain.Account) error {
	if err := r.fail["CreateAccount"]; err != nil {
		return err
	}
	if r.erased[a.CustomerID] {
		return domain.ErrCustomerErased
	}
	for _, e := range r.accounts {
		if e.CustomerID == a.CustomerID {
			return domain.ErrAccountExists
		}
	}
	r.accounts[a.ID] = a
	return nil
}

func (r *fakeRepo) GetAccount(_ context.Context, id string) (domain.Account, error) {
	if err := r.fail["GetAccount"]; err != nil {
		return domain.Account{}, err
	}
	a, ok := r.accounts[id]
	if !ok {
		return domain.Account{}, domain.ErrNotFound
	}
	return a, nil
}

func (r *fakeRepo) LockAccount(_ context.Context, id string) (domain.Account, error) {
	if err := r.fail["LockAccount"]; err != nil {
		return domain.Account{}, err
	}
	return r.GetAccount(context.Background(), id)
}

func (r *fakeRepo) ListAccounts(_ context.Context, customerID string, offset, limit int) ([]domain.Account, error) {
	if err := r.fail["ListAccounts"]; err != nil {
		return nil, err
	}
	var out []domain.Account
	for _, a := range r.accounts {
		if customerID == "" || a.CustomerID == customerID {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CustomerID < out[j].CustomerID })
	return out, nil
}

func (r *fakeRepo) RenameDerivedAccount(_ context.Context, customerID, name string, now time.Time) (bool, error) {
	if err := r.fail["RenameDerivedAccount"]; err != nil {
		return false, err
	}
	for id, a := range r.accounts {
		if a.CustomerID == customerID && a.NameDerived && a.Name != name {
			a.Name, a.UpdatedAt = name, now
			r.accounts[id] = a
			return true, nil
		}
	}
	return false, nil
}

func (r *fakeRepo) SetAccountState(_ context.Context, customerID, state string, now time.Time) (bool, error) {
	if err := r.fail["SetAccountState"]; err != nil {
		return false, err
	}
	for id, a := range r.accounts {
		if a.CustomerID == customerID && a.State != state && (state == domain.AccountClosed || a.State != domain.AccountClosed) {
			a.State, a.UpdatedAt = state, now
			r.accounts[id] = a
			return true, nil
		}
	}
	return false, nil
}

func (r *fakeRepo) SavePayment(_ context.Context, p domain.Payment) (domain.Payment, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.fail["SavePayment"]; err != nil {
		return domain.Payment{}, false, err
	}
	if r.raceWith != nil {
		r.payments[r.raceWith.ID] = *r.raceWith
	}
	for _, e := range r.payments {
		if e.AccountID == p.AccountID && e.IdempotencyKey == p.IdempotencyKey {
			return e, false, nil
		}
	}
	r.payments[p.ID] = p
	return p, true, nil
}

func (r *fakeRepo) WithPaymentLock(ctx context.Context, _, _ string, fn func(context.Context) error) error {
	if err := r.fail["WithPaymentLock"]; err != nil {
		return err
	}
	if r.lock != nil {
		r.lock.Lock()
		defer r.lock.Unlock()
	}
	if r.afterLock != nil {
		r.afterLock()
	}
	if r.commitErr == nil {
		return fn(ctx)
	}
	before := map[string]domain.Payment{}
	for id, p := range r.payments {
		before[id] = p
	}
	outboxBefore := len(r.outbox)
	if err := fn(ctx); err != nil {
		return err
	}
	r.payments, r.outbox = before, r.outbox[:outboxBefore]
	err := r.commitErr
	r.commitErr = nil // only the first commit fails
	return err
}

func (r *fakeRepo) GetPayment(_ context.Context, id string) (domain.Payment, error) {
	if err := r.fail["GetPayment"]; err != nil {
		return domain.Payment{}, err
	}
	p, ok := r.payments[id]
	if !ok {
		return domain.Payment{}, domain.ErrNotFound
	}
	return p, nil
}

func (r *fakeRepo) GetPaymentByKey(_ context.Context, accountID, key string) (domain.Payment, error) {
	if err := r.fail["GetPaymentByKey"]; err != nil {
		return domain.Payment{}, err
	}
	for _, p := range r.payments {
		if p.AccountID == accountID && p.IdempotencyKey == key {
			return p, nil
		}
	}
	return domain.Payment{}, domain.ErrNotFound
}

func (r *fakeRepo) ListPayments(_ context.Context, _ string, _, _ int) ([]domain.Payment, error) {
	if err := r.fail["ListPayments"]; err != nil {
		return nil, err
	}
	return []domain.Payment{{ID: "p"}}, nil
}

// PaymentMethodOnFile is the method of the account's newest payment that is not declined.
func (r *fakeRepo) PaymentMethodOnFile(_ context.Context, accountID string) (string, error) {
	if err := r.fail["PaymentMethodOnFile"]; err != nil {
		return "", err
	}
	var best domain.Payment
	found := false
	for _, p := range r.payments {
		if p.AccountID == accountID && p.Status != domain.PaymentDeclined && (!found || p.PaymentDate.After(best.PaymentDate)) {
			best, found = p, true
		}
	}
	if !found {
		return "", domain.ErrNotFound
	}
	return best.PaymentMethodID, nil
}

// HasPaymentMethod is true when one of the account's payments that is not declined carries the token.
func (r *fakeRepo) HasPaymentMethod(_ context.Context, accountID, ref string) (bool, error) {
	if err := r.fail["HasPaymentMethod"]; err != nil {
		return false, err
	}
	for _, p := range r.payments {
		if p.AccountID == accountID && p.PaymentMethodID == ref && p.Status != domain.PaymentDeclined {
			return true, nil
		}
	}
	return false, nil
}

func (r *fakeRepo) SaveConsent(_ context.Context, c domain.Consent) (domain.Consent, bool, error) {
	if err := r.fail["SaveConsent"]; err != nil {
		return domain.Consent{}, false, err
	}
	for _, e := range r.consents {
		if e.Active() && e.AccountID == c.AccountID && e.PaymentMethodRef == c.PaymentMethodRef && e.TextVersion == c.TextVersion && e.OrderID == c.OrderID {
			return e, false, nil
		}
	}
	r.consents[c.ID] = c
	return c, true, nil
}

func (r *fakeRepo) GetConsent(_ context.Context, id string) (domain.Consent, error) {
	if err := r.fail["GetConsent"]; err != nil {
		return domain.Consent{}, err
	}
	c, ok := r.consents[id]
	if !ok {
		return domain.Consent{}, domain.ErrNotFound
	}
	return c, nil
}

func (r *fakeRepo) ListConsents(_ context.Context, accountID string, _, _ int) ([]domain.Consent, error) {
	if err := r.fail["ListConsents"]; err != nil {
		return nil, err
	}
	var out []domain.Consent
	for _, c := range r.consents {
		if accountID == "" || c.AccountID == accountID {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (r *fakeRepo) WithdrawConsent(_ context.Context, id string, now time.Time) (bool, error) {
	if err := r.fail["WithdrawConsent"]; err != nil {
		return false, err
	}
	c, ok := r.consents[id]
	if !ok || !c.Active() {
		return false, nil
	}
	c.WithdrawnAt = now
	r.consents[id] = c
	return true, nil
}

func (r *fakeRepo) ConsentsFor(_ context.Context, accountID, method string) ([]domain.Consent, error) {
	if err := r.fail["ConsentsFor"]; err != nil {
		return nil, err
	}
	var out []domain.Consent
	for _, c := range r.consents {
		if c.AccountID == accountID && c.PaymentMethodRef == method {
			out = append(out, c)
		}
	}
	return out, nil
}

func (r *fakeRepo) ListPaymentsByKey(_ context.Context, key string) ([]domain.Payment, error) {
	if err := r.fail["ListPaymentsByKey"]; err != nil {
		return nil, err
	}
	var out []domain.Payment
	for _, p := range r.payments {
		if p.IdempotencyKey == key {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AccountID < out[j].AccountID })
	return out, nil
}

func (r *fakeRepo) VoidPayment(_ context.Context, id string, now time.Time) (bool, error) {
	if err := r.fail["VoidPayment"]; err != nil {
		return false, err
	}
	p, ok := r.payments[id]
	if !ok || p.Status != domain.PaymentDone {
		return false, nil
	}
	p.Status, p.VoidedAt, p.UpdatedAt = domain.PaymentVoided, now, now
	r.payments[id] = p
	return true, nil
}

func (r *fakeRepo) RefundPayment(_ context.Context, id, reference string, now time.Time) (bool, error) {
	if err := r.fail["RefundPayment"]; err != nil {
		return false, err
	}
	p, ok := r.payments[id]
	if !ok || p.Status != domain.PaymentDone {
		return false, nil
	}
	p.Status, p.RefundedAt, p.RefundReference, p.UpdatedAt = domain.PaymentRefunded, now, reference, now
	r.payments[id] = p
	return true, nil
}

func (r *fakeRepo) RecordVoid(_ context.Context, key, _ string, _ time.Time) error {
	if err := r.fail["RecordVoid"]; err != nil {
		return err
	}
	r.voids[key] = true
	return nil
}

func (r *fakeRepo) SaveOutboxEvent(_ context.Context, key string, event any) error {
	if err := r.fail["SaveOutboxEvent"]; err != nil {
		return err
	}
	r.outbox = append(r.outbox, outboxRow{key, event})
	return nil
}

func (r *fakeRepo) IsVoided(_ context.Context, key string) (bool, error) {
	if err := r.fail["IsVoided"]; err != nil {
		return false, err
	}
	return r.voids[key], nil
}

// fakeGateway counts its calls and answers with a scripted result.
type fakeGateway struct {
	calls   int
	result  domain.GatewayResult
	err     error
	voided  []string
	voidErr error
	// refunds are the requests the gateway was asked to refund; refundResult and refundErr script
	// the answer, and hang makes every call wait for its context, as a gateway that never answers.
	refunds      []domain.RefundRequest
	refundResult domain.RefundResult
	refundErr    error
	hang         bool
}

func (g *fakeGateway) Refund(ctx context.Context, req domain.RefundRequest) (domain.RefundResult, error) {
	if g.hang {
		<-ctx.Done()
		return domain.RefundResult{}, ctx.Err()
	}
	g.refunds = append(g.refunds, req)
	return g.refundResult, g.refundErr
}

func (g *fakeGateway) Void(ctx context.Context, reference string) error {
	if g.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	g.voided = append(g.voided, reference)
	return g.voidErr
}

func (g *fakeGateway) Capture(ctx context.Context, _ domain.CaptureRequest) (domain.GatewayResult, error) {
	if g.hang {
		<-ctx.Done()
		return domain.GatewayResult{}, ctx.Err()
	}
	g.calls++
	return g.result, g.err
}

func setup() (*fakeRepo, *fakeGateway, *useCase) {
	repo := newFakeRepo()
	gw := &fakeGateway{result: domain.GatewayResult{Approved: true, Reference: "ref-1"},
		refundResult: domain.RefundResult{Refunded: true, Reference: "rf-1"}}
	uc := New(repo, gw).(*useCase)
	uc.now = func() time.Time { return t0 }
	return repo, gw, uc
}

func request(accountID string) domain.CaptureRequest {
	return domain.CaptureRequest{
		AccountID: accountID, IdempotencyKey: "key-1", PaymentMethodID: "pm-1", Currency: "EUR", AmountMinor: 1250,
	}
}

func TestCreateAndReadAccount(t *testing.T) {
	_, _, uc := setup()
	ctx := context.Background()
	a, err := uc.CreateAccount(ctx, "cust-1", "", "")
	require.NoError(t, err)
	assert.Equal(t, t0, a.CreatedAt)

	got, err := uc.GetAccount(ctx, a.ID)
	require.NoError(t, err)
	assert.Equal(t, a, got)

	list, err := uc.ListAccounts(ctx, "cust-1", 0, 10)
	require.NoError(t, err)
	assert.Equal(t, []domain.Account{a}, list)
}

func TestCreateAccountFailures(t *testing.T) {
	repo, _, uc := setup()
	ctx := context.Background()
	_, err := uc.CreateAccount(ctx, " ", "", "")
	assert.ErrorIs(t, err, domain.ErrInvalid)

	_, err = uc.CreateAccount(ctx, "cust-1", "", "")
	require.NoError(t, err)
	_, err = uc.CreateAccount(ctx, "cust-1", "", "")
	assert.ErrorIs(t, err, domain.ErrAccountExists, "a customer has one account")

	repo.fail["CreateAccount"] = errBoom
	_, err = uc.CreateAccount(ctx, "cust-2", "", "")
	assert.ErrorIs(t, err, errBoom)
}

func TestGetAccountOfANonUUIDIsNotFound(t *testing.T) {
	repo, _, uc := setup()
	repo.fail["GetAccount"] = errBoom // never reached: the id cannot exist
	_, err := uc.GetAccount(context.Background(), "nope")
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestGetPaymentOfANonUUIDIsNotFound(t *testing.T) {
	repo, _, uc := setup()
	repo.fail["GetPayment"] = errBoom
	_, err := uc.GetPayment(context.Background(), "nope")
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestCaptureStoresAndGetReads(t *testing.T) {
	_, gw, uc := setup()
	ctx := context.Background()
	acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")

	p, replayed, err := uc.CapturePayment(ctx, request(acc.ID))
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, domain.PaymentDone, p.Status)
	assert.Equal(t, "ref-1", p.GatewayReference)
	assert.Equal(t, 1, gw.calls)

	got, err := uc.GetPayment(ctx, p.ID)
	require.NoError(t, err)
	assert.Equal(t, p, got)

	list, err := uc.ListPayments(ctx, acc.ID, 0, 10)
	require.NoError(t, err)
	assert.Len(t, list, 1)
}

func TestCaptureOfADeclinedPaymentIsStored(t *testing.T) {
	_, gw, uc := setup()
	gw.result = domain.GatewayResult{DeclineReason: "over limit"}
	acc, _ := uc.CreateAccount(context.Background(), "cust-1", "", "")
	p, _, err := uc.CapturePayment(context.Background(), request(acc.ID))
	require.NoError(t, err)
	assert.Equal(t, domain.PaymentDeclined, p.Status)
	assert.Equal(t, "over limit", p.DeclineReason)
}

func TestCaptureWithTheSameKeyAndRequestReplaysWithoutTheGateway(t *testing.T) {
	_, gw, uc := setup()
	ctx := context.Background()
	acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")
	first, _, err := uc.CapturePayment(ctx, request(acc.ID))
	require.NoError(t, err)

	again, replayed, err := uc.CapturePayment(ctx, request(acc.ID))
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, first, again, "the stored payment comes back unchanged")
	assert.Equal(t, 1, gw.calls, "a replay never asks the gateway again")
}

func TestCaptureWithTheSameKeyAndAnotherRequestIsRefused(t *testing.T) {
	_, gw, uc := setup()
	ctx := context.Background()
	acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")
	_, _, err := uc.CapturePayment(ctx, request(acc.ID))
	require.NoError(t, err)

	other := request(acc.ID)
	other.AmountMinor = 9999
	_, _, err = uc.CapturePayment(ctx, other)
	assert.ErrorIs(t, err, domain.ErrKeyReused)
	assert.Equal(t, 1, gw.calls)
}

func TestTheSameKeyOnAnotherAccountIsAnotherPayment(t *testing.T) {
	_, gw, uc := setup()
	ctx := context.Background()
	a1, _ := uc.CreateAccount(ctx, "cust-1", "", "")
	a2, _ := uc.CreateAccount(ctx, "cust-2", "", "")
	p1, _, err := uc.CapturePayment(ctx, request(a1.ID))
	require.NoError(t, err)
	p2, replayed, err := uc.CapturePayment(ctx, request(a2.ID))
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.NotEqual(t, p1.ID, p2.ID)
	assert.Equal(t, 2, gw.calls)
}

func TestCaptureRace(t *testing.T) {
	// Another request with the same key stored its payment between the lookup and the save.
	t.Run("same request: its payment is returned as a replay", func(t *testing.T) {
		repo, _, uc := setup()
		ctx := context.Background()
		acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")
		winner := domain.NewPayment(request(acc.ID), domain.GatewayResult{Approved: true, Reference: "winner"}, t0)
		repo.raceWith = &winner

		p, replayed, err := uc.CapturePayment(ctx, request(acc.ID))
		require.NoError(t, err)
		assert.True(t, replayed)
		assert.Equal(t, "winner", p.GatewayReference)
	})
	t.Run("another request: the key is reused", func(t *testing.T) {
		repo, _, uc := setup()
		ctx := context.Background()
		acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")
		other := request(acc.ID)
		other.AmountMinor = 1
		winner := domain.NewPayment(other, domain.GatewayResult{Approved: true}, t0)
		repo.raceWith = &winner

		_, _, err := uc.CapturePayment(ctx, request(acc.ID))
		assert.ErrorIs(t, err, domain.ErrKeyReused)
	})
}

func TestCaptureFailures(t *testing.T) {
	ctx := context.Background()
	t.Run("invalid request", func(t *testing.T) {
		_, gw, uc := setup()
		r := request(uuid.NewString())
		r.AmountMinor = 0
		_, _, err := uc.CapturePayment(ctx, r)
		assert.ErrorIs(t, err, domain.ErrInvalid)
		assert.Zero(t, gw.calls)
	})
	t.Run("non-UUID account", func(t *testing.T) {
		_, _, uc := setup()
		_, _, err := uc.CapturePayment(ctx, request("nope"))
		assert.ErrorIs(t, err, domain.ErrUnknownAccount)
	})
	t.Run("unknown account", func(t *testing.T) {
		_, gw, uc := setup()
		_, _, err := uc.CapturePayment(ctx, request(uuid.NewString()))
		assert.ErrorIs(t, err, domain.ErrUnknownAccount)
		assert.Zero(t, gw.calls)
	})
	t.Run("account lookup fails", func(t *testing.T) {
		repo, _, uc := setup()
		repo.fail["LockAccount"] = errBoom
		_, _, err := uc.CapturePayment(ctx, request(uuid.NewString()))
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("account closed after the request started but before the lock is taken", func(t *testing.T) {
		repo, gw, uc := setup()
		acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")
		repo.afterLock = func() {
			_, err := uc.SyncCustomer(ctx, "cust-1", "", "Closed")
			require.NoError(t, err)
		}
		_, _, err := uc.CapturePayment(ctx, request(acc.ID))
		assert.ErrorIs(t, err, domain.ErrAccountNotActive)
		assert.Zero(t, gw.calls)
		assert.Empty(t, repo.payments)
	})
	t.Run("key lookup fails", func(t *testing.T) {
		repo, gw, uc := setup()
		acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")
		repo.fail["GetPaymentByKey"] = errBoom
		_, _, err := uc.CapturePayment(ctx, request(acc.ID))
		assert.ErrorIs(t, err, errBoom)
		assert.Zero(t, gw.calls)
	})
	t.Run("gateway fails: nothing is stored, a retry asks again", func(t *testing.T) {
		repo, gw, uc := setup()
		acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")
		gw.err = errBoom
		_, _, err := uc.CapturePayment(ctx, request(acc.ID))
		assert.ErrorIs(t, err, errBoom)
		assert.Empty(t, repo.payments)

		gw.err = nil
		p, replayed, err := uc.CapturePayment(ctx, request(acc.ID))
		require.NoError(t, err)
		assert.False(t, replayed)
		assert.Equal(t, domain.PaymentDone, p.Status)
	})
	t.Run("save fails", func(t *testing.T) {
		repo, _, uc := setup()
		acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")
		repo.fail["SavePayment"] = errBoom
		_, _, err := uc.CapturePayment(ctx, request(acc.ID))
		assert.ErrorIs(t, err, errBoom)
	})
}

func TestReadsPassRepositoryErrorsThrough(t *testing.T) {
	repo, _, uc := setup()
	ctx := context.Background()
	repo.fail["ListAccounts"] = errBoom
	_, err := uc.ListAccounts(ctx, "", 0, 1)
	assert.ErrorIs(t, err, errBoom)
	repo.fail["ListPayments"] = errBoom
	_, err = uc.ListPayments(ctx, "", 0, 1)
	assert.ErrorIs(t, err, errBoom)
	none, err := uc.ListPayments(ctx, "not-a-uuid", 0, 1)
	require.NoError(t, err, "a filter that is no account id matches nothing, without asking the database")
	assert.Empty(t, none)
	repo.fail["GetPayment"] = errBoom
	_, err = uc.GetPayment(ctx, uuid.NewString())
	assert.ErrorIs(t, err, errBoom)
}

func TestCaptureReportsALockFailureWithoutAskingTheGateway(t *testing.T) {
	repo, gw, uc := setup()
	ctx := context.Background()
	acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")
	repo.fail["WithPaymentLock"] = errBoom
	_, _, err := uc.CapturePayment(ctx, request(acc.ID))
	assert.ErrorIs(t, err, errBoom)
	assert.Zero(t, gw.calls)
}

func TestACommitFailureAfterTheCaptureDoesNotCaptureTwice(t *testing.T) {
	repo := newFakeRepo()
	gw := gateway.NewMock()
	uc := New(repo, gw).(*useCase)
	uc.now = func() time.Time { return t0 }
	ctx := context.Background()
	acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")

	repo.commitErr = errBoom
	_, _, err := uc.CapturePayment(ctx, request(acc.ID))
	require.ErrorIs(t, err, errBoom)
	assert.Equal(t, 1, gw.Captures())
	_, err = repo.GetPaymentByKey(ctx, acc.ID, "key-1")
	require.ErrorIs(t, err, domain.ErrNotFound, "the commit failure lost the row")

	p, replayed, err := uc.CapturePayment(ctx, request(acc.ID))
	require.NoError(t, err)
	assert.False(t, replayed, "the retry stores the payment, it is not a replay of a stored one")
	assert.Equal(t, 1, gw.Captures(), "the gateway deduped the retry by its idempotency key")
	assert.Regexp(t, `^mock-`, p.GatewayReference)

	again, replayed, err := uc.CapturePayment(ctx, request(acc.ID))
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, p.ID, again.ID)
	assert.Equal(t, 1, gw.Captures())
}

func TestALowerCaseCurrencyIsRefusedBeforeTheGateway(t *testing.T) {
	_, gw, uc := setup()
	ctx := context.Background()
	acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")
	r := request(acc.ID)
	r.Currency = "eur"
	_, _, err := uc.CapturePayment(ctx, r)
	assert.ErrorIs(t, err, domain.ErrInvalid)
	assert.Zero(t, gw.calls)
}

func TestARetryAfterALostCommitWithAnotherBodyIsKeyReused(t *testing.T) {
	repo := newFakeRepo()
	gw := gateway.NewMock()
	uc := New(repo, gw).(*useCase)
	uc.now = func() time.Time { return t0 }
	ctx := context.Background()
	acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")

	repo.commitErr = errBoom
	_, _, err := uc.CapturePayment(ctx, request(acc.ID))
	require.ErrorIs(t, err, errBoom)

	other := request(acc.ID)
	other.AmountMinor = 9999
	_, _, err = uc.CapturePayment(ctx, other)
	assert.ErrorIs(t, err, domain.ErrKeyReused, "the gateway remembers the key: another body is a reused key, not a 500")
	assert.Equal(t, 1, gw.Captures())
}

func TestEnsureAccountCreatesOneAccountPerCustomer(t *testing.T) {
	repo, _, uc := setup()
	ctx := context.Background()

	created, err := uc.EnsureAccount(ctx, "cust-1", "Ada Lovelace")
	require.NoError(t, err)
	assert.True(t, created)
	list, err := uc.ListAccounts(ctx, "cust-1", 0, 10)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, "Billing account of Ada Lovelace", list[0].Name)
	assert.Equal(t, domain.AccountActive, list[0].State)
	assert.Equal(t, t0, list[0].CreatedAt)

	// A redelivery, or an account that a POST created first, is not a failure and creates nothing.
	created, err = uc.EnsureAccount(ctx, "cust-1", "Ada Lovelace")
	require.NoError(t, err)
	assert.False(t, created)
	assert.Len(t, repo.accounts, 1)

	// No name: the account is named after the customer id.
	created, err = uc.EnsureAccount(ctx, "cust-2", " ")
	require.NoError(t, err)
	assert.True(t, created)
	list, _ = uc.ListAccounts(ctx, "cust-2", 0, 10)
	assert.Equal(t, "Billing account of customer cust-2", list[0].Name)
}

func TestEnsureAccountAfterAnExplicitCreateKeepsTheExplicitAccount(t *testing.T) {
	_, _, uc := setup()
	ctx := context.Background()
	explicit, err := uc.CreateAccount(ctx, "cust-1", "Chosen name", "")
	require.NoError(t, err)

	created, err := uc.EnsureAccount(ctx, "cust-1", "Ada")
	require.NoError(t, err)
	assert.False(t, created)
	got, _ := uc.GetAccount(ctx, explicit.ID)
	assert.Equal(t, "Chosen name", got.Name)
}

func TestEnsureAccountFailures(t *testing.T) {
	repo, _, uc := setup()
	ctx := context.Background()
	_, err := uc.EnsureAccount(ctx, " ", "Ada")
	assert.ErrorIs(t, err, domain.ErrInvalid, "an event without a customer id can never succeed")

	repo.fail["CreateAccount"] = errBoom
	_, err = uc.EnsureAccount(ctx, "cust-1", "Ada")
	assert.ErrorIs(t, err, errBoom, "a storage failure is returned so the event is retried")
}

func accountOf(t *testing.T, uc ports.UseCase, customerID string) domain.Account {
	t.Helper()
	list, err := uc.ListAccounts(context.Background(), customerID, 0, 10)
	require.NoError(t, err)
	require.Len(t, list, 1)
	return list[0]
}

func TestSyncCustomerRenamesADerivedAccountAndFollowsTheStatus(t *testing.T) {
	_, _, uc := setup()
	ctx := context.Background()
	_, err := uc.EnsureAccount(ctx, "cust-1", "Ada Lovelace")
	require.NoError(t, err)

	changed, err := uc.SyncCustomer(ctx, "cust-1", "Ada King", "Suspended")
	require.NoError(t, err)
	assert.True(t, changed)
	a := accountOf(t, uc, "cust-1")
	assert.Equal(t, "Billing account of Ada King", a.Name)
	assert.Equal(t, domain.AccountInactive, a.State)

	// The same event again changes nothing; reactivating reopens the account.
	changed, err = uc.SyncCustomer(ctx, "cust-1", "Ada King", "Suspended")
	require.NoError(t, err)
	assert.False(t, changed, "idempotent")
	changed, err = uc.SyncCustomer(ctx, "cust-1", "Ada King", "active")
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, domain.AccountActive, accountOf(t, uc, "cust-1").State)
}

func TestSyncCustomerKeepsAChosenName(t *testing.T) {
	_, _, uc := setup()
	ctx := context.Background()
	_, err := uc.CreateAccount(ctx, "cust-1", "Chosen name", "")
	require.NoError(t, err)

	changed, err := uc.SyncCustomer(ctx, "cust-1", "Ada King", "")
	require.NoError(t, err)
	assert.False(t, changed)
	assert.Equal(t, "Chosen name", accountOf(t, uc, "cust-1").Name)

	// A POST without a name is derived: the customer's name is followed.
	_, err = uc.CreateAccount(ctx, "cust-2", "", "")
	require.NoError(t, err)
	changed, err = uc.SyncCustomer(ctx, "cust-2", "Bob", "")
	require.NoError(t, err)
	assert.True(t, changed)
	assert.Equal(t, "Billing account of Bob", accountOf(t, uc, "cust-2").Name)
}

func TestSyncCustomerWithoutNameOrStatusOrAccountIsANoOp(t *testing.T) {
	_, _, uc := setup()
	ctx := context.Background()
	_, err := uc.EnsureAccount(ctx, "cust-1", "Ada")
	require.NoError(t, err)

	changed, err := uc.SyncCustomer(ctx, "cust-1", " ", " ")
	require.NoError(t, err)
	assert.False(t, changed)
	changed, err = uc.SyncCustomer(ctx, "nobody", "Ada", "Closed")
	require.NoError(t, err)
	assert.False(t, changed, "a customer without an account has nothing to follow")
}

func TestSyncCustomerRefusals(t *testing.T) {
	repo, _, uc := setup()
	ctx := context.Background()
	_, err := uc.EnsureAccount(ctx, "cust-1", "Ada")
	require.NoError(t, err)

	_, err = uc.SyncCustomer(ctx, " ", "Ada", "Active")
	assert.ErrorIs(t, err, domain.ErrInvalid)
	_, err = uc.SyncCustomer(ctx, "cust-1", "Ada King", "Pending")
	assert.ErrorIs(t, err, domain.ErrInvalid)
	assert.Equal(t, "Billing account of Ada", accountOf(t, uc, "cust-1").Name, "an unknown status writes nothing, not even the rename")

	repo.fail["RenameDerivedAccount"] = errBoom
	_, err = uc.SyncCustomer(ctx, "cust-1", "Ada King", "Closed")
	assert.ErrorIs(t, err, errBoom)
	delete(repo.fail, "RenameDerivedAccount")
	repo.fail["SetAccountState"] = errBoom
	_, err = uc.SyncCustomer(ctx, "cust-1", "Ada King", "Closed")
	assert.ErrorIs(t, err, errBoom)
}

func TestClosedIsTerminalForLateCustomerEvents(t *testing.T) {
	ctx := context.Background()
	for name, late := range map[string]string{"updated Active after deleted stays closed": "Active", "Suspended after Closed stays closed": "Suspended"} {
		t.Run(name, func(t *testing.T) {
			_, _, uc := setup()
			_, err := uc.EnsureAccount(ctx, "cust-1", "Ada")
			require.NoError(t, err)
			closed, err := uc.SyncCustomer(ctx, "cust-1", "", "Closed")
			require.NoError(t, err)
			require.True(t, closed)

			changed, err := uc.SyncCustomer(ctx, "cust-1", "Ada", late)
			require.NoError(t, err)
			assert.False(t, changed)
			assert.Equal(t, domain.AccountClosed, accountOf(t, uc, "cust-1").State)
		})
	}
}

func TestCaptureRefusesAnAccountThatIsNotActive(t *testing.T) {
	ctx := context.Background()
	for _, status := range []string{"Suspended", "Closed"} {
		t.Run(status, func(t *testing.T) {
			_, gw, uc := setup()
			acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")
			_, err := uc.SyncCustomer(ctx, "cust-1", "", status)
			require.NoError(t, err)

			_, _, err = uc.CapturePayment(ctx, request(acc.ID))
			assert.ErrorIs(t, err, domain.ErrAccountNotActive)
			assert.Zero(t, gw.calls)
		})
	}
}

func TestReplayOfACaptureMadeBeforeTheAccountClosedReturnsTheOriginal(t *testing.T) {
	ctx := context.Background()
	_, gw, uc := setup()
	acc, _ := uc.CreateAccount(ctx, "cust-1", "", "")
	first, _, err := uc.CapturePayment(ctx, request(acc.ID))
	require.NoError(t, err)
	_, err = uc.SyncCustomer(ctx, "cust-1", "", "Closed")
	require.NoError(t, err)

	again, replayed, err := uc.CapturePayment(ctx, request(acc.ID))
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, first, again)
	assert.Equal(t, 1, gw.calls)

	other := request(acc.ID)
	other.AmountMinor = 1
	_, _, err = uc.CapturePayment(ctx, other)
	assert.ErrorIs(t, err, domain.ErrKeyReused, "a different body is still a mismatch")
	other.IdempotencyKey = "key-2"
	_, _, err = uc.CapturePayment(ctx, other)
	assert.ErrorIs(t, err, domain.ErrAccountNotActive, "a new key is a new charge")
}

func TestAnErasedCustomerGetsNoAccountAndNothingFollowsIt(t *testing.T) {
	ctx := context.Background()
	repo, _, uc := setup()
	repo.erased = map[string]bool{"cust-1": true}

	created, err := uc.EnsureAccount(ctx, "cust-1", "Ada")
	require.NoError(t, err, "the late created event is acknowledged")
	assert.False(t, created)
	assert.Empty(t, repo.accounts)

	_, err = uc.CreateAccount(ctx, "cust-1", "", "")
	assert.ErrorIs(t, err, domain.ErrCustomerErased, "the REST create is refused")

	changed, err := uc.SyncCustomer(ctx, "cust-1", "Ada King", "Active")
	require.NoError(t, err)
	assert.False(t, changed)
	_, err = uc.EnsureAccount(ctx, "cust-2", "Grace")
	require.NoError(t, err)
	changed, err = uc.SyncCustomer(ctx, "cust-2", "Grace H", "")
	require.NoError(t, err)
	assert.True(t, changed, "another customer is followed as before")

	repo.fail["CustomerErased"] = errBoom
	_, err = uc.SyncCustomer(ctx, "cust-1", "Ada", "")
	assert.ErrorIs(t, err, errBoom, "a ledger that cannot be read is retried, never skipped")
}
