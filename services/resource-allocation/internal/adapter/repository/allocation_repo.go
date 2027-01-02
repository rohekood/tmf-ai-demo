// Package repository stores the resource catalog, the pools and the resource orders in PostgreSQL
// through GORM.
package repository

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"tmf/services/resource-allocation/internal/core/domain"
	"tmf/services/resource-allocation/internal/core/ports"
)

// Repo implements ports.Repository.
type Repo struct{ db *gorm.DB }

// NewRepo returns a repository over db.
func NewRepo(db *gorm.DB) *Repo { return &Repo{db: db} }

var _ ports.Repository = (*Repo)(nil)

func notFound(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.ErrNotFound
	}
	return err
}

func (r *Repo) ListSpecifications(ctx context.Context) ([]domain.Specification, error) {
	var rows []SpecificationModel
	if err := GetTx(ctx, r.db).Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]domain.Specification, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
	}
	return out, nil
}

func (r *Repo) GetSpecification(ctx context.Context, id string) (domain.Specification, error) {
	var m SpecificationModel
	if err := GetTx(ctx, r.db).First(&m, "id = ?", id).Error; err != nil {
		return domain.Specification{}, notFound(err)
	}
	return m.toDomain(), nil
}

// poolQuery counts each specification's pool: its resources, and those held by an order item.
// A retired resource is not stock: it is in neither total nor allocated, only in retired.
const poolQuery = `SELECT s.id, s.name, s.resource_type,
  count(p.id) FILTER (WHERE p.retired_at IS NULL) AS total,
  count(p.allocated_item_id) FILTER (WHERE p.retired_at IS NULL) AS allocated,
  count(p.id) FILTER (WHERE p.retired_at IS NOT NULL) AS retired
FROM resource_specifications s LEFT JOIN pool_items p ON p.resource_specification_id = s.id`

func (r *Repo) ListPools(ctx context.Context) ([]domain.Pool, error) {
	var rows []PoolModel
	if err := GetTx(ctx, r.db).Raw(poolQuery + " GROUP BY s.id ORDER BY s.id").Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]domain.Pool, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
	}
	return out, nil
}

func (r *Repo) GetPool(ctx context.Context, specificationID string) (domain.Pool, error) {
	var rows []PoolModel
	if err := GetTx(ctx, r.db).Raw(poolQuery+" WHERE s.id = ? GROUP BY s.id", specificationID).Scan(&rows).Error; err != nil {
		return domain.Pool{}, err
	}
	if len(rows) == 0 {
		return domain.Pool{}, domain.ErrNotFound
	}
	return rows[0].toDomain(), nil
}

// CreateOrder inserts the order and its items unless the external id has an order already (the
// unique key on external_id), in which case that order is returned. A concurrent insert of the
// same external id waits for the first transaction, then inserts nothing.
func (r *Repo) CreateOrder(ctx context.Context, o domain.Order) (domain.Order, bool, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return domain.Order{}, false, err
	}
	row := orderModel(o)
	res := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row)
	if res.Error != nil {
		return domain.Order{}, false, res.Error
	}
	if res.RowsAffected == 0 {
		existing, err := r.FindOrder(ctx, domain.OrderRef{ExternalID: o.ExternalID}, false)
		return existing, false, err
	}
	items := make([]OrderItemModel, len(o.Items))
	for i, it := range o.Items {
		items[i] = OrderItemModel{
			ID: it.UID, ResourceOrderID: o.ID, Position: i, ItemID: it.ID, Action: it.Action,
			ResourceSpecificationID: it.SpecificationID, State: it.State, Reason: it.Reason,
		}
	}
	if err := tx.Create(&items).Error; err != nil {
		return domain.Order{}, false, err
	}
	return o, true, nil
}

// allocateSQL takes the first free resource of a specification (oldest first) for an order item in
// one statement. FOR UPDATE SKIP LOCKED lets concurrent allocations take different resources
// instead of waiting for, or choosing, the same one; the row is checked again once locked, so one
// that a committed allocation took meanwhile is not taken twice, and a resource a committed
// retirement took out of service meanwhile is not taken at all (retired_at IS NULL is part of
// every one of the statements, the waiting ones included). The unique indexes on
// pool_items.allocated_item_id and on the live resource_order_items.pool_item_id are the
// database's own refusal of a double allocation should this statement ever be bypassed.
const allocateSQL = `UPDATE pool_items SET allocated_item_id = @item, allocated_at = @now
WHERE id = (SELECT id FROM pool_items WHERE resource_specification_id = @spec AND allocated_item_id IS NULL
            AND retired_at IS NULL ORDER BY seq LIMIT 1 FOR UPDATE SKIP LOCKED)
RETURNING id, value`

// SKIP LOCKED finds nothing both when the pool is empty and when its free-looking resources are all
// locked by transactions that may yet roll back (their allocation is invisible until they commit).
// freeLookingSQL tells the two apart: it counts the rows a plain read sees as free, locked or not.
// waitSQL then waits (no SKIP LOCKED) for the oldest of them, until its holder commits (the row is
// taken: the round repeats) or rolls back (the row is ours: the round takes it).
const (
	freeLookingSQL = `SELECT count(*) FROM pool_items WHERE resource_specification_id = ? AND allocated_item_id IS NULL AND retired_at IS NULL`
	waitSQL        = `SELECT id FROM pool_items WHERE resource_specification_id = ? AND allocated_item_id IS NULL
AND retired_at IS NULL ORDER BY seq LIMIT 1 FOR UPDATE`
)

// maxRounds bounds the rounds of try, wait for the contenders, try again. A round that waits ends
// when its contender does and the wait holds no lock afterwards (see waitForContender), so with
// many waiters one request may need a round per transaction that holds a resource of the pool: the
// bound is well above the size of a pool that is worked by that many concurrent orders. More than
// that means the pool keeps changing under the request: ErrAllocationContended (retried by the
// caller) rather than an unbounded wait.
var maxRounds = 64

// contentionTimeout bounds one wait for a contending transaction (lock_timeout): a holder stuck
// with its transaction open must not hold the request for ever.
var contentionTimeout = 10 * time.Second

type allocated struct{ ID, Value string }

// heldSQL reads the resource an order item holds already.
const heldSQL = `SELECT id, value, resource_specification_id AS specification_id FROM pool_items WHERE allocated_item_id = ?`

type held struct{ ID, Value, SpecificationID string }

// Allocate takes a free resource of the pool for the order item. It is idempotent: an item that
// holds a resource of the specification already gets that one back and nothing more is taken (an
// item that holds one of another specification is a domain.ErrInvalidRequest). ErrPoolExhausted means the pool
// has no resource that is free or might still become so; a resource that is free but locked by a
// concurrent transaction is waited for, so a contender that rolls back never turns a request into
// a false exhaustion. The wait holds no lock once it ends (see round), so allocations of one
// resource each never deadlock with each other; an order of several items can still deadlock with
// another that holds what it waits for, and a wait can time out: both are ErrAllocationContended,
// to retry the whole order.
func (r *Repo) Allocate(ctx context.Context, itemUID, specificationID string, now time.Time) (domain.Allocation, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return domain.Allocation{}, err
	}
	var mine []held
	if err := tx.Raw(heldSQL, itemUID).Scan(&mine).Error; err != nil {
		return domain.Allocation{}, err
	}
	if len(mine) > 0 {
		if mine[0].SpecificationID != specificationID {
			return domain.Allocation{}, fmt.Errorf("%w: the key already holds a resource of %s, not %s", domain.ErrInvalidRequest, mine[0].SpecificationID, specificationID)
		}
		return domain.Allocation{ID: mine[0].ID, Value: mine[0].Value}, nil
	}
	args := map[string]any{"item": itemUID, "now": now, "spec": specificationID}
	for round := 0; round < maxRounds; round++ {
		done, alloc, err := r.round(ctx, tx, itemUID, specificationID, args)
		if done || err != nil {
			return alloc, err
		}
	}
	return domain.Allocation{}, fmt.Errorf("%w: the pool of %s kept changing for %d rounds", domain.ErrAllocationContended, specificationID, maxRounds)
}

// round is one try of Allocate: take a free resource, or else wait for the contender of one. It
// runs in a savepoint, and a round that takes nothing rolls back to it (before it waits, and again
// when the wait ends), which frees every row lock the round took on the way. FOR UPDATE keeps the
// lock of a row that no longer qualifies once a contender committed its allocation (in the
// statement that takes the resource, which meets such rows, and in the wait), and waiters that
// keep such locks while they wait for other rows wait for each other in a cycle: a deadlock
// (40P01), which is no pool exhaustion. A round that takes a resource releases the savepoint
// instead and keeps what it took. done is false when the round waited and the caller is to try
// again.
func (r *Repo) round(ctx context.Context, tx *gorm.DB, itemUID, specificationID string, args map[string]any) (done bool, alloc domain.Allocation, err error) {
	if err := tx.Exec("SAVEPOINT " + roundSavepoint).Error; err != nil {
		return true, alloc, err
	}
	var got []allocated
	if err := tx.Raw(allocateSQL, args).Scan(&got).Error; err != nil {
		return true, alloc, contended(err)
	}
	if len(got) > 0 {
		if err := tx.Exec("RELEASE SAVEPOINT " + roundSavepoint).Error; err != nil {
			return true, alloc, err
		}
		if err := tx.Model(&OrderItemModel{}).Where("id = ?", itemUID).Update("pool_item_id", got[0].ID).Error; err != nil {
			return true, alloc, err
		}
		return true, domain.Allocation{ID: got[0].ID, Value: got[0].Value}, nil
	}
	// Nothing was taken: free the locks of the rows the statement passed before it waits for others.
	if err := tx.Exec("ROLLBACK TO SAVEPOINT " + roundSavepoint).Error; err != nil {
		return true, alloc, err
	}
	var free int64
	if err := tx.Raw(freeLookingSQL, specificationID).Scan(&free).Error; err != nil {
		return true, alloc, err
	}
	if free == 0 {
		return true, alloc, domain.ErrPoolExhausted
	}
	if err := r.waitForContender(ctx, tx, specificationID); err != nil {
		return true, alloc, err
	}
	// The rollback also puts lock_timeout back: a transaction-local setting made inside a
	// savepoint is undone with it, so the rest of the transaction is not bound by the wait's.
	return false, alloc, tx.Exec("ROLLBACK TO SAVEPOINT " + roundSavepoint).Error
}

// waitForContender blocks until the transaction holding the oldest free-looking resource of the
// pool ends, bounded by contentionTimeout and by the deadline of ctx (a wait must not outlive the
// caller's budget). The wait is only there to block: the round that called it rolls its locks back
// and the next round takes the resource, if there still is one.
func (r *Repo) waitForContender(ctx context.Context, tx *gorm.DB, specificationID string) error {
	if err := setLockTimeout(tx, waitBound(ctx)); err != nil {
		return err
	}
	var ids []string
	if err := tx.Raw(waitSQL, specificationID).Scan(&ids).Error; err != nil {
		return contended(err)
	}
	return nil
}

// roundSavepoint names the savepoint of a round of Allocate.
const roundSavepoint = "allocate_round"

// waitBound is how long one wait may last: contentionTimeout, or less when ctx expires sooner. It
// is at least a millisecond, because lock_timeout 0 would mean no bound at all.
func waitBound(ctx context.Context) time.Duration {
	bound := contentionTimeout
	if deadline, ok := ctx.Deadline(); ok {
		bound = min(bound, time.Until(deadline))
	}
	return max(bound, time.Millisecond)
}

func setLockTimeout(tx *gorm.DB, d time.Duration) error {
	return tx.Exec("SELECT set_config('lock_timeout', ?, true)", fmt.Sprint(d.Milliseconds())).Error
}

// Postgres error codes of a wait that cannot go on: the transaction was chosen as the victim of a
// deadlock, or waited longer than lock_timeout.
const (
	pgDeadlockDetected = "40P01"
	pgLockNotAvailable = "55P03"
)

// contended maps a deadlock or lock timeout to ErrAllocationContended and passes any other error on.
func contended(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == pgDeadlockDetected || pgErr.Code == pgLockNotAvailable) {
		return fmt.Errorf("%w: %w", domain.ErrAllocationContended, err)
	}
	return err
}

func (r *Repo) FindOrder(ctx context.Context, ref domain.OrderRef, forUpdate bool) (domain.Order, error) {
	q := GetTx(ctx, r.db)
	if forUpdate {
		q = q.Clauses(clause.Locking{Strength: "UPDATE"})
	}
	var m OrderModel
	var err error
	if ref.ID != "" {
		err = q.First(&m, "id = ?", ref.ID).Error
	} else {
		err = q.First(&m, "external_id = ?", ref.ExternalID).Error
	}
	if err != nil {
		return domain.Order{}, notFound(err)
	}
	orders, err := r.withItems(ctx, []OrderModel{m})
	if err != nil {
		return domain.Order{}, err
	}
	return orders[0], nil
}

// itemsQuery reads the items of orders; each carries the resource the network inventory reserved
// for it (resource_ref and resource_value, kept once it is cancelled).
const itemsQuery = `SELECT * FROM resource_order_items WHERE resource_order_id IN ? ORDER BY position`

// withItems reads the items of the orders in one query and assembles the domain orders.
func (r *Repo) withItems(ctx context.Context, rows []OrderModel) ([]domain.Order, error) {
	ids := make([]string, len(rows))
	for i, m := range rows {
		ids[i] = m.ID
	}
	var items []OrderItemModel
	if err := GetTx(ctx, r.db).Raw(itemsQuery, ids).Scan(&items).Error; err != nil {
		return nil, err
	}
	byOrder := map[string][]domain.OrderItem{}
	for _, it := range items {
		byOrder[it.ResourceOrderID] = append(byOrder[it.ResourceOrderID], it.toDomain())
	}
	out := make([]domain.Order, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain(byOrder[m.ID])
	}
	return out, nil
}

// SaveAllocation records the resource the inventory reserved on the order item.
func (r *Repo) SaveAllocation(ctx context.Context, itemUID string, a domain.Allocation) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	return tx.Model(&OrderItemModel{}).Where("id = ?", itemUID).
		Updates(map[string]any{"resource_ref": a.ID, "resource_value": a.Value}).Error
}

// StoreRelease stores the release of the items (domain.Order.Release): each becomes cancelled with
// its date and reason, and the order row takes o's state (completed while another item holds a
// resource, cancelled once none does). Only a completed item can be released: an item in any
// other state means a release already stored it, which the order's row lock prevents, and the
// whole write is refused with ErrConflict rather than counted twice. The pool resources are freed
// by ReleaseResources (the stand-in inventory's Release).
func (r *Repo) StoreRelease(ctx context.Context, o domain.Order, released []domain.OrderItem) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	for _, it := range released {
		res := tx.Model(&OrderItemModel{}).Where("id = ? AND state = ?", it.UID, domain.StateCompleted).
			Updates(map[string]any{"state": domain.StateCancelled, "cancelled_at": it.CancelledAt, "cancellation_reason": it.CancellationReason})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return fmt.Errorf("%w: order item %s of order %s does not hold a resource to release", domain.ErrConflict, it.ID, o.ID)
		}
	}
	return tx.Model(&OrderModel{}).Where("id = ?", o.ID).Updates(map[string]any{
		"state": o.State, "cancellation_reason": o.CancellationReason, "updated_at": o.UpdatedAt, "cancelled_at": o.CancelledAt,
	}).Error
}

// ReleaseResources frees the pool resources the order items (by UID) hold and unlinks the items
// from them (the order item keeps the resource it held as history in resource_ref and
// resource_value, and the live-item unique index must not still name a resource that is free
// again); an item that holds none changes nothing.
func (r *Repo) ReleaseResources(ctx context.Context, itemUIDs []string) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	if len(itemUIDs) == 0 {
		return nil
	}
	if err := tx.Model(&PoolItemModel{}).Where("allocated_item_id IN ?", itemUIDs).
		Updates(map[string]any{"allocated_item_id": nil, "allocated_at": nil}).Error; err != nil {
		return err
	}
	return tx.Model(&OrderItemModel{}).Where("id IN ?", itemUIDs).Update("pool_item_id", nil).Error
}

func (r *Repo) ListOrders(ctx context.Context, f domain.OrderFilter) ([]domain.Order, int64, error) {
	q := GetTx(ctx, r.db).Model(&OrderModel{})
	if f.ExternalID != "" {
		q = q.Where("external_id = ?", f.ExternalID)
	}
	if f.State != "" {
		q = q.Where("state = ?", f.State)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []OrderModel
	if err := q.Order("created_at DESC, id").Offset(f.Offset).Limit(f.Limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	if len(rows) == 0 {
		return []domain.Order{}, total, nil
	}
	orders, err := r.withItems(ctx, rows)
	return orders, total, err
}

// ListPoolResources lists a pool's resources, oldest first, retired ones included. The state
// filter: free is in service and not held, allocated is held (a retired resource can still be
// held), retired is out of service.
func (r *Repo) ListPoolResources(ctx context.Context, specificationID string, f domain.PoolResourceFilter) ([]domain.PoolResource, int64, error) {
	q := GetTx(ctx, r.db).Model(&PoolItemModel{}).Where("resource_specification_id = ?", specificationID)
	switch f.State {
	case domain.ResourceFree:
		q = q.Where("allocated_item_id IS NULL AND retired_at IS NULL")
	case domain.ResourceAllocated:
		q = q.Where("allocated_item_id IS NOT NULL")
	case domain.ResourceRetired:
		q = q.Where("retired_at IS NOT NULL")
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []PoolItemModel
	if err := q.Order("seq").Offset(f.Offset).Limit(f.Limit).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	out := make([]domain.PoolResource, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
	}
	return out, total, nil
}

// addResourceSQL inserts a resource, or puts a retired one of the same value back in service (its
// seq stays, so it is handed out as the oldest it is). A value that is in service conflicts with
// the unique key and updates nothing: no row comes back.
const addResourceSQL = `INSERT INTO pool_items (resource_specification_id, value) VALUES (?, ?)
ON CONFLICT (resource_specification_id, value) DO UPDATE SET retired_at = NULL
WHERE pool_items.retired_at IS NOT NULL
RETURNING id, resource_specification_id, value, allocated_item_id, allocated_at, retired_at`

func (r *Repo) AddPoolResource(ctx context.Context, specificationID, value string) (domain.PoolResource, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return domain.PoolResource{}, err
	}
	var rows []PoolItemModel
	if err := tx.Raw(addResourceSQL, specificationID, value).Scan(&rows).Error; err != nil {
		return domain.PoolResource{}, err
	}
	if len(rows) == 0 {
		return domain.PoolResource{}, fmt.Errorf("%w: %s is in the pool of %s already", domain.ErrConflict, value, specificationID)
	}
	return rows[0].toDomain(), nil
}

// retireSQL stamps the first retirement and keeps the date of an earlier one. The row lock waits
// for a transaction that holds the resource (an allocation that may roll back): once the update
// commits, no allocation statement selects the resource any more.
const retireSQL = `UPDATE pool_items SET retired_at = COALESCE(retired_at, ?)
WHERE id = ? AND resource_specification_id = ?
RETURNING id, resource_specification_id, value, allocated_item_id, allocated_at, retired_at`

func (r *Repo) RetirePoolResource(ctx context.Context, specificationID, id string, now time.Time) (domain.PoolResource, error) {
	tx, err := WriteTx(ctx)
	if err != nil {
		return domain.PoolResource{}, err
	}
	var rows []PoolItemModel
	if err := tx.Raw(retireSQL, now, id, specificationID).Scan(&rows).Error; err != nil {
		return domain.PoolResource{}, err
	}
	if len(rows) == 0 {
		return domain.PoolResource{}, domain.ErrNotFound
	}
	return rows[0].toDomain(), nil
}
