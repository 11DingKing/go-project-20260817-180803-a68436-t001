// Package allocation implements the atomic matching and exclusive locking of
// material needs against real-time warehouse inventory. All matching happens
// inside the store's write transaction so that concurrent requests from
// multiple districts cannot over-issue the same stock: the first match that
// reserves a quantity decrements available stock, and any concurrent match
// observes the reduced availability.
package allocation

import (
	"errors"
	"sort"
	"time"

	"flooddispatch/internal/domain"
	"flooddispatch/internal/store"
)

var (
	// ErrInsufficientInventory is returned when no warehouse can satisfy all
	// items of a need; the need is left in NeedPending.
	ErrInsufficientInventory = errors.New("insufficient inventory to match need")
	// ErrNeedNotFound is returned when a referenced need does not exist.
	ErrNeedNotFound = errors.New("need not found")
	// ErrAllocationNotFound is returned when a referenced allocation does not exist.
	ErrAllocationNotFound = errors.New("allocation not found")
	// ErrEmptyNeed is returned when a need has no line items.
	ErrEmptyNeed = errors.New("need has no items")
	// ErrInvalidQuantity is returned when a need item has a non-positive quantity.
	ErrInvalidQuantity = errors.New("need item quantity must be positive")
	// ErrNeedNotPending is returned when re-matching a need that is not pending.
	ErrNeedNotPending = errors.New("need is not pending")
)

// Allocator matches material needs against inventory and manages locks.
type Allocator struct {
	store *store.Store
}

// New creates an Allocator backed by the given store.
func New(s *store.Store) *Allocator {
	return &Allocator{store: s}
}

// ValidateNeed checks that a need is well-formed before matching.
func ValidateNeed(need *domain.MaterialNeed) error {
	if len(need.Items) == 0 {
		return ErrEmptyNeed
	}
	for _, it := range need.Items {
		if it.Quantity <= 0 {
			return ErrInvalidQuantity
		}
	}
	return nil
}

// MatchAndLock atomically matches a need against inventory from warehouses
// serving the need's district and creates exclusive locks plus an allocation
// order. The operation is all-or-nothing: if any item cannot be fully
// satisfied by a single serving warehouse, no locks are created and the need
// is moved to NeedPending.
func (a *Allocator) MatchAndLock(need *domain.MaterialNeed) (*domain.AllocationOrder, error) {
	return a.match(need, false)
}

// MatchCrossDistrict is like MatchAndLock but allows matching against any
// warehouse, not only those serving the district. It is used by the city-level
// cross-district adjudication.
func (a *Allocator) MatchCrossDistrict(need *domain.MaterialNeed) (*domain.AllocationOrder, error) {
	return a.match(need, true)
}

func (a *Allocator) match(need *domain.MaterialNeed, allowCrossDistrict bool) (*domain.AllocationOrder, error) {
	if err := ValidateNeed(need); err != nil {
		return nil, err
	}
	var (
		order    *domain.AllocationOrder
		matchErr error
	)
	a.store.Mutate(func(tx *store.Txn) {
		warehouseID, ok := findWarehouse(tx, need, allowCrossDistrict)
		if !ok {
			need.Status = domain.NeedPending
			tx.Needs()[need.ID] = need
			matchErr = ErrInsufficientInventory
			return
		}
		order = lockInTxn(tx, need, warehouseID)
	})
	return order, matchErr
}

// ProcessPending re-attempts matching for all Needs in NeedPending status,
// ordered by urgency (critical first) then submission time. Higher-urgency
// pending needs are matched before lower-urgency ones when stock is scarce.
func (a *Allocator) ProcessPending() []*domain.AllocationOrder {
	var created []*domain.AllocationOrder
	a.store.Mutate(func(tx *store.Txn) {
		var pending []*domain.MaterialNeed
		for _, n := range tx.Needs() {
			if n.Status == domain.NeedPending {
				pending = append(pending, n)
			}
		}
		sort.Slice(pending, func(i, j int) bool {
			if pending[i].UrgencyLevel != pending[j].UrgencyLevel {
				return pending[i].UrgencyLevel > pending[j].UrgencyLevel
			}
			return pending[i].SubmittedAt.Before(pending[j].SubmittedAt)
		})
		for _, n := range pending {
			warehouseID, ok := findWarehouse(tx, n, false)
			if !ok {
				continue
			}
			created = append(created, lockInTxn(tx, n, warehouseID))
		}
	})
	return created
}

// RollbackLocks releases all active locks for an allocation, restoring the
// reserved quantity to inventory availability. Used on transport failure.
func (a *Allocator) RollbackLocks(allocationID string) error {
	var err error
	a.store.Mutate(func(tx *store.Txn) {
		order := tx.Orders()[allocationID]
		if order == nil {
			err = ErrAllocationNotFound
			return
		}
		ReleaseLocksTxn(tx, order)
		if order.Status.CanTransitionTo(domain.AllocationFailed) {
			order.Status = domain.AllocationFailed
		}
	})
	return err
}

// FulfillLocks marks all active locks for an allocation as fulfilled,
// permanently consuming the reserved stock. Used on successful delivery.
func (a *Allocator) FulfillLocks(allocationID string) error {
	var err error
	a.store.Mutate(func(tx *store.Txn) {
		order := tx.Orders()[allocationID]
		if order == nil {
			err = ErrAllocationNotFound
			return
		}
		FulfillLocksTxn(tx, order)
	})
	return err
}

// ReleaseLocksTxn releases all active locks for the given order, restoring
// inventory availability. It does not change order or need status; the caller
// manages those. The caller must already hold the store write lock.
func ReleaseLocksTxn(tx *store.Txn, order *domain.AllocationOrder) {
	for _, lockID := range order.LockIDs {
		lock := tx.Locks()[lockID]
		if lock == nil || lock.Status != domain.LockActive {
			continue
		}
		key := domain.InventoryKey(lock.WarehouseID, lock.MaterialType)
		inv := tx.Inventory()[key]
		if inv != nil {
			inv.Locked -= lock.Quantity
			if inv.Locked < 0 {
				inv.Locked = 0
			}
		}
		lock.Status = domain.LockRolledBack
	}
}

// FulfillLocksTxn marks all active locks for the order as fulfilled,
// permanently consuming the reserved stock. The caller must already hold the
// store write lock.
func FulfillLocksTxn(tx *store.Txn, order *domain.AllocationOrder) {
	for _, lockID := range order.LockIDs {
		lock := tx.Locks()[lockID]
		if lock == nil || lock.Status != domain.LockActive {
			continue
		}
		key := domain.InventoryKey(lock.WarehouseID, lock.MaterialType)
		inv := tx.Inventory()[key]
		if inv != nil {
			inv.Total -= lock.Quantity
			if inv.Total < 0 {
				inv.Total = 0
			}
			inv.Locked -= lock.Quantity
			if inv.Locked < 0 {
				inv.Locked = 0
			}
		}
		lock.Status = domain.LockFulfilled
	}
}

// lockInTxn creates exclusive locks and an allocation order for a need against
// the given warehouse. The caller must hold the store write lock.
func lockInTxn(tx *store.Txn, need *domain.MaterialNeed, warehouseID string) *domain.AllocationOrder {
	now := time.Now()
	order := &domain.AllocationOrder{
		ID:          domain.NewID("ALLOC"),
		NeedID:      need.ID,
		DistrictID:  need.DistrictID,
		WarehouseID: warehouseID,
		Items:       append([]domain.NeedItem(nil), need.Items...),
		Status:      domain.AllocationCreated,
		CreatedAt:   now,
	}
	for _, item := range need.Items {
		key := domain.InventoryKey(warehouseID, item.MaterialType)
		inv := tx.Inventory()[key]
		inv.Locked += item.Quantity
		lock := &domain.InventoryLock{
			ID:           domain.NewID("LOCK"),
			WarehouseID:  warehouseID,
			MaterialType: item.MaterialType,
			Quantity:     item.Quantity,
			AllocationID: order.ID,
			NeedID:       need.ID,
			Status:       domain.LockActive,
			CreatedAt:    now,
		}
		tx.Locks()[lock.ID] = lock
		order.LockIDs = append(order.LockIDs, lock.ID)
	}
	tx.Orders()[order.ID] = order
	need.Status = domain.NeedAllocated
	tx.Needs()[need.ID] = need
	return order
}

// findWarehouse returns a warehouse able to satisfy all items of the need.
// Warehouses serving the district are preferred; when allowCrossDistrict is
// true, any warehouse may be chosen (city-level adjudication). Selection is
// deterministic by warehouse ID.
func findWarehouse(tx *store.Txn, need *domain.MaterialNeed, allowCrossDistrict bool) (string, bool) {
	serving, other := partitionWarehouses(tx, need.DistrictID)
	if wid, ok := firstFit(tx, serving, need); ok {
		return wid, true
	}
	if !allowCrossDistrict {
		return "", false
	}
	return firstFit(tx, other, need)
}

func partitionWarehouses(tx *store.Txn, districtID string) (serving, other []*domain.Warehouse) {
	for _, w := range tx.Warehouses() {
		serves := false
		for _, d := range w.DistrictIDs {
			if d == districtID {
				serves = true
				break
			}
		}
		if serves {
			serving = append(serving, w)
		} else {
			other = append(other, w)
		}
	}
	sort.Slice(serving, func(i, j int) bool { return serving[i].ID < serving[j].ID })
	sort.Slice(other, func(i, j int) bool { return other[i].ID < other[j].ID })
	return serving, other
}

func firstFit(tx *store.Txn, ws []*domain.Warehouse, need *domain.MaterialNeed) (string, bool) {
	for _, w := range ws {
		if hasAll(tx, w.ID, need) {
			return w.ID, true
		}
	}
	return "", false
}

func hasAll(tx *store.Txn, warehouseID string, need *domain.MaterialNeed) bool {
	for _, item := range need.Items {
		inv := tx.Inventory()[domain.InventoryKey(warehouseID, item.MaterialType)]
		if inv == nil || inv.Available() < item.Quantity {
			return false
		}
	}
	return true
}
