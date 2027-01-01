package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/core/ports"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// systemUser is the audit identity of a write that must not name a person: the erase itself and
// every write made on behalf of an erased customer.
var systemUser = audituser.SystemUser("shopping-cart")

type postgresCartRepo struct {
	db *gorm.DB
	// keys derive the customer_ref the tombstone ledger is keyed by; nil: no ledger check (the
	// service always sets it, see WithErasureKeys).
	keys *erasure.Keys
}

// Option configures the repository and the event store.
type Option func(*options)

type options struct{ keys *erasure.Keys }

// WithErasureKeys makes every write check the tombstone ledger first (docs/architecture/PERSONAL_DATA.md
// s.4.5): a cart of an erased customer is not stored, and a write made by an erased customer's id
// is a write of the system (see guard).
func WithErasureKeys(keys *erasure.Keys) Option { return func(o *options) { o.keys = keys } }

func resolve(opts []Option) options {
	var o options
	for _, f := range opts {
		f(&o)
	}
	return o
}

func NewCartRepository(db *gorm.DB, opts ...Option) ports.CartRepository {
	return &postgresCartRepo{db: db, keys: resolve(opts).keys}
}

// WithUser executes the function within a transaction context that has app.current_user set to
// the acting user, a uuid in its canonical form.
func (r *postgresCartRepo) WithUser(ctx context.Context, fn func(tx *gorm.DB) error) error {
	// The consumer stores the X-User-ID header under the typed rabbitmq.ContextKeyUserID.
	userID, _ := ctx.Value(rabbitmq.ContextKeyUserID).(string)
	if userID == "" {
		userID = systemUser
	}
	// A customer's own writes record the customer's id as user_name, and the erase matches it exactly
	// (PERSONAL_DATA.md 4.8): a uuid actor is recorded in the canonical form (lower case, hyphenated),
	// the form customer_id has. Any other subject (staff, operator) is recorded as given.
	userID = erasure.CanonicalCustomerID(userID)

	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT set_config('app.current_user', ?, true)", userID).Error; err != nil {
			return err
		}
		return fn(tx)
	})
}

// cartTxKey carries the transaction opened by WithCartLock, so Get and Save called from its
// callback run inside it.
type cartTxKey struct{}

// cartLocksKey carries the cartLocks of the WithCartLock transaction in ctx.
type cartLocksKey struct{}

// cartLocks is the set of cart ids whose advisory locks one WithCartLock transaction holds. It
// is created by the outermost call and shared, by pointer, with every nested call, because the
// locks are held until the transaction ends, not until the nested callback returns: an id is
// never removed, so a sibling call after an earlier one has returned still sees it. It belongs
// to one transaction and is never shared between transactions.
type cartLocks struct {
	mu    sync.Mutex
	ids   map[string]struct{}
	ended bool // the transaction has committed or rolled back; set by end
}

// end marks the transaction finished, so a ctx captured from it cannot join it later.
func (l *cartLocks) end() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ended = true
}

// acquire records cartID as held, or returns ErrLockOrder when it is not held yet and is lower
// than a held id. It returns ErrStaleCartTx once the transaction has ended.
func (l *cartLocks) acquire(cartID string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended {
		return ErrStaleCartTx
	}
	if _, ok := l.ids[cartID]; ok {
		return nil
	}
	for id := range l.ids {
		if cartID < id {
			return ErrLockOrder
		}
	}
	l.ids[cartID] = struct{}{}
	return nil
}

// ErrLockOrder is returned by a nested WithCartLock that would take the lock of a cart id lower
// than one the transaction already holds (and does not hold itself). Two commands locking the
// same carts in opposite orders deadlock (40P01), so the rule is enforced, not just documented:
// lock several carts in ascending cart id order. It is permanent: retrying the same code path
// fails the same way.
var ErrLockOrder = rabbitmq.Permanent(errors.New("cart locks must be taken in ascending cart id order"))

// ErrStaleCartTx is returned by a WithCartLock whose ctx carries a WithCartLock transaction that
// has already committed or rolled back (a ctx captured from a callback and used after it
// returned), or that carries no lock state at all. Joining it would run on a dead transaction and
// inherit its stale held set, so the call fails instead of silently starting a fresh transaction:
// a captured ctx is a caller bug, and a fresh one would hide it (and take locks the caller did not
// expect to be new). Use the ctx the caller of WithCartLock received, or a ctx that never carried
// a transaction, to start a new one. It is permanent: retrying the same code path fails the same way.
var ErrStaleCartTx = rabbitmq.Permanent(errors.New("ctx carries a finished WithCartLock transaction"))

// conn returns the transaction WithCartLock put in ctx, else the plain connection.
func (r *postgresCartRepo) conn(ctx context.Context) *gorm.DB {
	if tx, ok := ctx.Value(cartTxKey{}).(*gorm.DB); ok {
		return tx
	}
	return r.db.WithContext(ctx)
}

// Advisory-lock key space: WithCartLock uses the single-key form
// pg_advisory_xact_lock(hashtextextended(cartId, 0)), unchanged since before it became
// re-entrant, so replicas of different versions lock the same key during a rolling deploy and
// no update is lost. Advisory locks share one database-wide key space, and the single-key
// (bigint) form is separate from the two-key (int, int) form. Any future advisory lock in the
// shopping-cart database must therefore use the two-key form (with its own first key), never
// the single-key form, so it cannot collide with a cart lock. Do not change this key scheme
// without taking both the old and the new lock for a release.

// WithCartLock runs fn in one transaction holding a per-cart lock, so a read-modify-write of
// the cart (Get then Save) cannot interleave with another command for the same cart, in this
// process or in another replica. The lock is pg_advisory_xact_lock(hashtextextended(cartId, 0)):
// unlike SELECT ... FOR UPDATE it also serialises the creation of a cart
// that has no row yet, and it is released at commit or rollback. hashtextextended is a 64-bit
// hash, so two cart ids that collide just serialise against each other: harmless extra waiting,
// never a wrong result. fn must pass the ctx it is
// given to Get and Save, which then join the transaction (and its app.current_user for the
// audit trigger).
//
// It is re-entrant: when ctx already carries a WithCartLock transaction, the nested call joins
// it instead of opening a second one (whose lock on the same cart would self-deadlock), and
// takes its own cart's lock inside it; a lock the transaction already holds is granted again at
// once. Advisory transaction locks are released only at commit or rollback, so every cart a
// nested call locked stays held after its callback returns. A command that locks several carts
// must therefore do so in ascending cart id order to avoid deadlocks between replicas: a
// nested call for a cart not yet held whose id is lower than ANY cart the transaction holds
// (including ones locked by earlier, already returned, nested calls) fails with ErrLockOrder
// before touching the database. The held set is one per transaction, shared by all nested calls.
// A ctx captured from a callback and used after the transaction ended fails with ErrStaleCartTx.
func (r *postgresCartRepo) WithCartLock(ctx context.Context, cartID string, fn func(ctx context.Context) error) error {
	lock := func(tx *gorm.DB) error {
		return tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", cartID).Error
	}
	if tx, ok := ctx.Value(cartTxKey{}).(*gorm.DB); ok {
		held, ok := ctx.Value(cartLocksKey{}).(*cartLocks)
		if !ok || held == nil {
			return ErrStaleCartTx
		}
		if err := held.acquire(cartID); err != nil {
			return err
		}
		if err := lock(tx); err != nil {
			return err
		}
		return fn(ctx)
	}
	return r.WithUser(ctx, func(tx *gorm.DB) error {
		if err := lock(tx); err != nil {
			return err
		}
		held := &cartLocks{ids: map[string]struct{}{cartID: {}}}
		// Marked ended when fn returns, before the commit or rollback, so no later call can
		// join this transaction through a captured ctx.
		defer held.end()
		txCtx := context.WithValue(ctx, cartTxKey{}, tx)
		txCtx = context.WithValue(txCtx, cartLocksKey{}, held)
		return fn(txCtx)
	})
}

func (r *postgresCartRepo) Get(ctx context.Context, id string) (*domain.Cart, error) {
	var dao CartTable
	err := r.conn(ctx).Preload("Items").First(&dao, "id = ?", id).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("db get failed: %w", err)
	}
	return toDomainCart(&dao), nil
}

// outboxHeaders returns the headers stored on the outbox rows Save writes, per the GAP-012
// contract (docs/design/01_architecture_eda.md s.4.2): a JSON object with the keys user,
// X-User-ID (the acting user, from the consumed X-User-ID or the BFF's user) and X-Correlation-ID
// (of the message being handled). The Authorization bearer token is never stored, because the row
// sits at rest in the database; the relay re-attaches only these keys. nil when ctx holds none.
func outboxHeaders(ctx context.Context) []byte {
	headers := map[string]string{}
	user, _ := ctx.Value(rabbitmq.ContextKeyUserID).(string)
	if user == "" {
		user, _ = ctx.Value(rabbitmq.ContextKeyUser).(string)
	}
	if user != "" {
		headers[rabbitmq.HeaderUser] = user
		headers[rabbitmq.HeaderUserID] = user
	}
	if corr, _ := ctx.Value(rabbitmq.ContextKeyCorrelationID).(string); corr != "" {
		headers[rabbitmq.HeaderCorrelationID] = corr
	}
	if len(headers) == 0 {
		return nil
	}
	// Marshalling a map[string]string cannot fail.
	b, _ := json.Marshal(headers)
	return b
}

// Save stores the cart and its outbox events. It checks the tombstone ledger first, under the
// customer's lock (see guard): a cart whose customer was erased is not stored and queues nothing
// (carts are operational data with no retention duty, PERSONAL_DATA.md s.4.5.3: dropped, not
// anonymised), and a write whose acting user was erased is made as the system.
func (r *postgresCartRepo) Save(ctx context.Context, cart *domain.Cart, events []domain.OutboxEvent) error {
	dao := toDAOCart(cart)
	save := func(tx *gorm.DB) error {
		hctx, customerGone, _, err := r.guard(ctx, tx, cart.CustomerID)
		if err != nil || customerGone {
			return err
		}
		return saveCart(tx, dao, toDAOOutbox(events, outboxHeaders(hctx)))
	}
	if tx, ok := ctx.Value(cartTxKey{}).(*gorm.DB); ok {
		return save(tx)
	}
	return r.WithUser(ctx, save)
}

func saveCart(tx *gorm.DB, dao *CartTable, outboxDAOs []OutboxTable) error {
	// UPSERT Strategy using Clauses to ensure Parent exists before Children
	// 1. Save Parent (Cart)
	if err := tx.Clauses(clause.OnConflict{
		UpdateAll: true,
	}).Omit("Items").Create(dao).Error; err != nil {
		return err
	}

	// 2. Save Items
	// Strategy: Delete all existing items and re-insert (easiest for full replace)
	// Or Upsert items. Given we append in UseCase, full replace is safer to sync state.
	if err := tx.Delete(&CartItemTable{}, "cart_id = ?", dao.ID).Error; err != nil {
		return err
	}

	if len(dao.Items) > 0 {
		if err := tx.Create(&dao.Items).Error; err != nil {
			return err
		}
	}

	// 3. Save Events
	if len(outboxDAOs) > 0 {
		if err := tx.Create(&outboxDAOs).Error; err != nil {
			return err
		}
	}
	return nil
}

func (r *postgresCartRepo) UpsertPrice(ctx context.Context, price *domain.ProductPrice) error {
	dao := toDAOPrice(price)
	return r.WithUser(ctx, func(tx *gorm.DB) error {
		return tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&dao).Error
	})
}

func (r *postgresCartRepo) GetPrice(ctx context.Context, offeringID string) (*domain.ProductPrice, error) {
	var dao ProductPriceTable
	err := r.db.WithContext(ctx).First(&dao, "id = ?", offeringID).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return toDomainPrice(&dao), nil
}

// eventStore writes outbox events on their own, for facts that are no cart write.
type eventStore struct {
	repo *postgresCartRepo
}

// NewEventStore returns the outbox-only writer.
func NewEventStore(db *gorm.DB, opts ...Option) ports.EventStore {
	return &eventStore{repo: &postgresCartRepo{db: db, keys: resolve(opts).keys}}
}

// SaveEvents stores the events as PENDING outbox rows, with the headers (acting user, correlation
// id) of ctx, so the relay publishes them as the user's events. The events are addressed to the
// acting user, so when that user was erased there is nobody to tell and nothing is stored.
func (s *eventStore) SaveEvents(ctx context.Context, events []domain.OutboxEvent) error {
	if len(events) == 0 {
		return nil
	}
	return s.repo.WithUser(ctx, func(tx *gorm.DB) error {
		hctx, _, actorGone, err := s.repo.guard(ctx, tx, "")
		if err != nil || actorGone {
			return err
		}
		rows := toDAOOutbox(events, outboxHeaders(hctx))
		return tx.Create(&rows).Error
	})
}
