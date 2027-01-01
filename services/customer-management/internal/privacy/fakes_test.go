package privacy_test

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	kit "tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/customer-management/internal/domain"
	"tmf/services/customer-management/internal/privacy"
)

const (
	refKeyHex    = "abababababababababababababababababababababababababababababababab"
	ledgerKeyHex = "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
)

func testKeys(t *testing.T) *kit.Keys {
	t.Helper()
	env := map[string]string{kit.EnvRefKey: refKeyHex, kit.EnvLedgerKey: ledgerKeyHex}
	k, err := kit.LoadKeys(func(n string) string { return env[n] })
	require.NoError(t, err)
	return k
}

func consumerKeys(t *testing.T) *kit.Keys {
	t.Helper()
	k, err := kit.LoadConsumerKeys(func(n string) string { return map[string]string{kit.EnvRefKey: refKeyHex}[n] })
	require.NoError(t, err)
	return k
}

// memJournal is an in-memory erasure journal: ObjectAppender, ObjectReader and the privacy.Journal.
type memJournal struct {
	mu        sync.Mutex
	objects   map[string][]byte
	appendErr error
	failFor   string // a customer id whose append fails, the others succeed
	voidErr   error
	writer    *kit.Writer
}

func newMemJournal(keys *kit.Keys) *memJournal {
	j := &memJournal{objects: map[string][]byte{}}
	j.writer = kit.NewWriter(keys, j)
	return j
}

func (j *memJournal) PutIfAbsent(_ context.Context, key string, body []byte) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.appendErr != nil {
		return j.appendErr
	}
	if j.voidErr != nil && strings.HasPrefix(key, kit.VoidPrefix) {
		return j.voidErr
	}
	if _, ok := j.objects[key]; !ok {
		j.objects[key] = body
	}
	return nil
}

func (j *memJournal) List(_ context.Context, prefix string) ([]string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	var keys []string
	for k := range j.objects {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys, nil
}

func (j *memJournal) Get(_ context.Context, key string) ([]byte, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	b, ok := j.objects[key]
	if !ok {
		return nil, errors.New("no such object")
	}
	return b, nil
}

func (j *memJournal) AppendRequest(ctx context.Context, requestID, customerID string) (kit.RequestEntry, error) {
	if j.failFor != "" && j.failFor == customerID {
		return kit.RequestEntry{}, errors.New("bucket unreachable for " + customerID)
	}
	return j.writer.AppendRequest(ctx, requestID, customerID)
}

func (j *memJournal) AppendVoid(ctx context.Context, requestID, customerRef, reason, voidedBy string) (kit.VoidEntry, error) {
	return j.writer.AppendVoid(ctx, requestID, customerRef, reason, voidedBy)
}

func (j *memJournal) count(prefix string) int {
	keys, _ := j.List(context.Background(), prefix)
	return len(keys)
}

// fakeTM runs fn in place; it counts the transactions it opened.
type fakeTM struct {
	err   error
	calls int
	users []any
}

func (f *fakeTM) RunInTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	f.calls++
	f.users = append(f.users, ctx.Value(domain.UserContextKey))
	if f.err != nil {
		return f.err
	}
	return fn(ctx)
}

// fakeRunner is the kit's TxRunner over an in-memory state table.
type fakeRunner struct {
	store   *fakeStore
	lockErr error
	setErr  error
	txErr   error
	setTo   []kit.State
	users   []any
}

func (r *fakeRunner) InTx(ctx context.Context, fn func(ctx context.Context, tx kit.StateTx) error) error {
	r.users = append(r.users, ctx.Value(domain.UserContextKey))
	if r.txErr != nil {
		return r.txErr
	}
	return fn(ctx, runnerTx{r})
}

type runnerTx struct{ r *fakeRunner }

func (t runnerTx) LockState(_ context.Context, id string) (kit.State, error) {
	if t.r.lockErr != nil {
		return "", t.r.lockErr
	}
	row, ok := t.r.store.rows[id]
	if !ok {
		return "", domain.ErrNotFound
	}
	return kit.State(row.State), nil
}

func (t runnerTx) SetState(_ context.Context, id string, s kit.State) error {
	if t.r.setErr != nil {
		return t.r.setErr
	}
	t.r.store.rows[id].State = domain.ErasureState(s)
	t.r.setTo = append(t.r.setTo, s)
	return nil
}

// fakeStore is domain.ErasureStore in memory, with an error to inject per method.
type fakeStore struct {
	mu         sync.Mutex
	rows       map[string]*domain.ErasureRequest
	errs       map[string]error
	redacted   []string
	scrubbed   []string
	stripped   []string
	locked     []string
	lockedRefs []string
	pruned     []time.Time
	pruneN     int64
	onLock     func()
	onPrune    func()
	voids      [][]string
	customers  []string
	attempts   []error
	onRunnable func()
	pending    int
	overdue    int
	restoredID string
}

func newFakeStore() *fakeStore {
	return &fakeStore{rows: map[string]*domain.ErasureRequest{}, errs: map[string]error{}}
}

func (s *fakeStore) RecordIntent(_ context.Context, r domain.ErasureRequest) (domain.ErasureRequest, bool, error) {
	if err := s.errs["RecordIntent"]; err != nil {
		return domain.ErasureRequest{}, false, err
	}
	for _, o := range s.rows {
		if o.CustomerRef == r.CustomerRef && o.State == domain.ErasureCommitted {
			return *o, false, nil
		}
	}
	r.State = domain.ErasureCommitted
	s.rows[r.RequestID] = &r
	return r, true, nil
}

func (s *fakeStore) FindErased(_ context.Context, ref string) (*domain.ErasureRequest, error) {
	if err := s.errs["FindErased"]; err != nil {
		return nil, err
	}
	for _, o := range s.rows {
		if o.CustomerRef == ref && (o.State == domain.ErasureDeleted || o.State == domain.ErasureCompleted) {
			c := *o
			return &c, nil
		}
	}
	return nil, domain.ErrNotFound
}

func (s *fakeStore) Get(_ context.Context, id string) (*domain.ErasureRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.errs["Get"]; err != nil {
		return nil, err
	}
	r, ok := s.rows[id]
	if !ok {
		return nil, domain.ErrNotFound
	}
	c := *r
	return &c, nil
}

func (s *fakeStore) Runnable(context.Context, int) ([]domain.ErasureRequest, error) {
	if s.onRunnable != nil {
		s.onRunnable()
	}
	if err := s.errs["Runnable"]; err != nil {
		return nil, err
	}
	var out []domain.ErasureRequest
	for _, r := range s.rows {
		if r.State == domain.ErasureCommitted {
			out = append(out, *r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RequestID < out[j].RequestID })
	return out, nil
}

func (s *fakeStore) RecordAttempt(_ context.Context, _ string, cause error) error {
	s.attempts = append(s.attempts, cause)
	return s.errs["RecordAttempt"]
}

func (s *fakeStore) AddConfirmation(_ context.Context, ref, service string, c domain.ErasureConfirmation) (bool, bool, error) {
	if err := s.errs["AddConfirmation"]; err != nil {
		return false, false, err
	}
	for _, r := range s.rows {
		if r.CustomerRef != ref {
			continue
		}
		if r.Confirmations == nil {
			r.Confirmations = map[string]domain.ErasureConfirmation{}
		}
		r.Confirmations[service] = c
		done := r.State == domain.ErasureDeleted && len(r.MissingServices()) == 0
		if done {
			r.State = domain.ErasureCompleted
		}
		return true, done, nil
	}
	return false, false, nil
}

func (s *fakeStore) RecordVoid(_ context.Context, id, reason, by, approver string) error {
	s.voids = append(s.voids, []string{id, reason, by, approver})
	return s.errs["RecordVoid"]
}

func (s *fakeStore) Restore(_ context.Context, r domain.ErasureRequest) (string, error) {
	if err := s.errs["Restore"]; err != nil {
		return "", err
	}
	r.State = domain.ErasureDeleted
	s.rows[r.RequestID] = &r
	if s.restoredID != "" {
		return s.restoredID, nil
	}
	return r.RequestID, nil
}

func (s *fakeStore) Counts(context.Context, time.Duration) (int, int, error) {
	return s.pending, s.overdue, s.errs["Counts"]
}

func (s *fakeStore) CustomerIDs(_ context.Context, after string, limit int) ([]string, error) {
	if err := s.errs["CustomerIDs"]; err != nil {
		return nil, err
	}
	var out []string
	for _, id := range s.customers {
		if id > after && len(out) < limit {
			out = append(out, id)
		}
	}
	return out, nil
}

func (s *fakeStore) RedactAudit(_ context.Context, id, tombstone string) (int64, error) {
	if !kit.IsTombstoneID(tombstone) {
		return 0, errors.New("not a tombstone id")
	}
	s.redacted = append(s.redacted, id)
	return 1, s.errs["RedactAudit"]
}

func (s *fakeStore) StripOutboxIdentity(_ context.Context, id string) (int64, error) {
	s.stripped = append(s.stripped, id)
	return 1, s.errs["StripOutboxIdentity"]
}

func (s *fakeStore) LockParty(_ context.Context, partyID string) error {
	s.locked = append(s.locked, partyID)
	return s.errs["LockParty"]
}

func (s *fakeStore) LockCustomer(_ context.Context, ref string) error {
	s.lockedRefs = append(s.lockedRefs, ref)
	if s.onLock != nil {
		s.onLock()
	}
	return s.errs["LockCustomer"]
}

func (s *fakeStore) PruneLedger(_ context.Context, cutoff time.Time) (int64, error) {
	s.pruned = append(s.pruned, cutoff)
	if s.onPrune != nil {
		s.onPrune()
	}
	return s.pruneN, s.errs["PruneLedger"]
}

func (s *fakeStore) ScrubOutbox(_ context.Context, id string, _ time.Duration) (int64, error) {
	s.scrubbed = append(s.scrubbed, id)
	return 1, s.errs["ScrubOutbox"]
}

// fakeRepo is domain.Repository: only the calls the service makes.
type fakeRepo struct {
	domain.Repository
	customers map[string]bool
	created   map[string]time.Time
	party     map[string]string                // customer id -> party id
	status    map[string]domain.CustomerStatus // customer id -> status (unset: Active)
	searchErr error
	getErr    error
	delErr    error
	deleted   []string
}

func (r *fakeRepo) GetCustomer(_ context.Context, id string) (*domain.Customer, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	if !r.customers[id] {
		return nil, domain.ErrNotFound
	}
	return &domain.Customer{ID: id, CreatedAt: r.created[id], PartyID: r.party[id]}, nil
}

func (r *fakeRepo) SearchCustomers(_ context.Context, criteria map[string]any) ([]domain.Customer, error) {
	if r.searchErr != nil {
		return nil, r.searchErr
	}
	var out []domain.Customer
	for id := range r.customers {
		if r.party[id] == criteria["party_id"] {
			st := r.status[id]
			if st == "" {
				st = domain.CustomerStatusActive
			}
			out = append(out, domain.Customer{ID: id, PartyID: r.party[id], Status: st})
		}
	}
	return out, nil
}

func (r *fakeRepo) DeleteCustomer(_ context.Context, id string) error {
	if r.delErr != nil {
		return r.delErr
	}
	if !r.customers[id] {
		return domain.ErrNotFound
	}
	delete(r.customers, id)
	r.deleted = append(r.deleted, id)
	return nil
}

type fakeEvents struct {
	err     error
	failKey string // the only routing key whose publish fails
	events  []string
}

func (e *fakeEvents) Publish(_ context.Context, key string, payload any) error {
	if e.err != nil {
		return e.err
	}
	if e.failKey != "" && e.failKey == key {
		return errors.New("publish failed")
	}
	e.events = append(e.events, key+":"+payload.(map[string]string)["id"])
	return nil
}

// rig is a service over the fakes.
type rig struct {
	t       *testing.T
	keys    *kit.Keys
	journal *memJournal
	store   *fakeStore
	runner  *fakeRunner
	tm      *fakeTM
	repo    *fakeRepo
	events  *fakeEvents
	svc     *privacy.Service
}

func newRig(t *testing.T) *rig {
	t.Helper()
	keys := testKeys(t)
	store := newFakeStore()
	r := &rig{
		t: t, keys: keys, journal: newMemJournal(keys), store: store,
		runner: &fakeRunner{store: store}, tm: &fakeTM{},
		repo: &fakeRepo{customers: map[string]bool{"cust-1": true}}, events: &fakeEvents{},
	}
	r.svc = privacy.New(privacy.Config{ExpectedServices: []string{"account-payment", "quote"}, OutboxRetention: time.Hour, SystemUser: "system.customer-management"},
		keys, r.journal, r.store, r.runner, r.tm, r.repo, r.events)
	return r
}

func (r *rig) build(keys *kit.Keys, runner kit.TxRunner, repo domain.Repository) *privacy.Service {
	return privacy.New(privacy.Config{ExpectedServices: []string{"account-payment", "quote"}, OutboxRetention: time.Hour, SystemUser: "system.customer-management"},
		keys, r.journal, r.store, runner, r.tm, repo, r.events)
}

func newServiceWithKeys(r *rig, keys *kit.Keys) *privacy.Service {
	return r.build(keys, r.runner, r.repo)
}

func newServiceWithRunner(r *rig, runner kit.TxRunner) *privacy.Service {
	return r.build(r.keys, runner, r.repo)
}

func newServiceWithRepo(r *rig, repo domain.Repository) *privacy.Service {
	return r.build(r.keys, r.runner, repo)
}

// racingRunner runs a hook before the first transaction (another actor changes the request after the
// service read it) and after it (and before the next one).
type racingRunner struct {
	*fakeRunner
	before      func()
	afterDelete func()
	calls       int
}

func (r *racingRunner) InTx(ctx context.Context, fn func(ctx context.Context, tx kit.StateTx) error) error {
	r.calls++
	if r.calls == 1 && r.before != nil {
		r.before()
	}
	err := r.fakeRunner.InTx(ctx, fn)
	if r.calls == 1 && r.afterDelete != nil {
		r.afterDelete()
	}
	return err
}

// selectiveRepo fails the delete of one customer.
type selectiveRepo struct {
	*fakeRepo
	failID string
}

func (r *selectiveRepo) DeleteCustomer(ctx context.Context, id string) error {
	if id == r.failID {
		return errors.New("deadlock")
	}
	return r.fakeRepo.DeleteCustomer(ctx, id)
}

func isPermanent(err error) bool { return rabbitmq.IsPermanent(err) }

var privacyErrSameApprover = privacy.ErrSameApprover

func stringsReader(s string) *strings.Reader { return strings.NewReader(s) }
