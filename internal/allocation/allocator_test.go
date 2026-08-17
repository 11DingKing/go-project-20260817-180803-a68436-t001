package allocation

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flooddispatch/internal/domain"
	"flooddispatch/internal/store"
)

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.New("")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	return s
}

// setupTwoDistricts seeds D1 served by W1, D2 served by W2, each with stock.
func setupTwoDistricts(t *testing.T) *store.Store {
	t.Helper()
	s := newTestStore(t)
	s.Mutate(func(tx *store.Txn) {
		tx.Districts()["D1"] = &domain.District{ID: "D1", Name: "D1"}
		tx.Districts()["D2"] = &domain.District{ID: "D2", Name: "D2"}
		tx.Warehouses()["W1"] = &domain.Warehouse{ID: "W1", Name: "W1", DistrictIDs: []string{"D1"}}
		tx.Warehouses()["W2"] = &domain.Warehouse{ID: "W2", Name: "W2", DistrictIDs: []string{"D2"}}
		tx.Inventory()["W1:water_pump"] = &domain.InventoryItem{WarehouseID: "W1", MaterialType: domain.MaterialWaterPump, Total: 10}
		tx.Inventory()["W1:lifeboat"] = &domain.InventoryItem{WarehouseID: "W1", MaterialType: domain.MaterialLifeboat, Total: 4}
		tx.Inventory()["W2:water_pump"] = &domain.InventoryItem{WarehouseID: "W2", MaterialType: domain.MaterialWaterPump, Total: 10}
	})
	return s
}

func TestAllocatorMatchAndLockSuccess(t *testing.T) {
	t.Parallel()
	s := setupTwoDistricts(t)
	a := New(s)
	need := &domain.MaterialNeed{
		ID:           "NEED-1",
		DistrictID:   "D1",
		Items:        []domain.NeedItem{{MaterialType: domain.MaterialWaterPump, Quantity: 3}, {MaterialType: domain.MaterialLifeboat, Quantity: 2}},
		UrgencyLevel: domain.UrgencyHigh,
		Status:       domain.NeedSubmitted,
		SubmittedAt:  time.Now(),
	}
	order, err := a.MatchAndLock(need)
	if err != nil {
		t.Fatalf("MatchAndLock: %v", err)
	}
	if order.WarehouseID != "W1" {
		t.Fatalf("expected W1, got %s", order.WarehouseID)
	}
	if len(order.LockIDs) != 2 {
		t.Fatalf("expected 2 locks, got %d", len(order.LockIDs))
	}
	s.View(func(tx *store.Txn) {
		if got := tx.Inventory()["W1:water_pump"].Locked; got != 3 {
			t.Fatalf("water_pump locked = %d, want 3", got)
		}
		if got := tx.Inventory()["W1:lifeboat"].Locked; got != 2 {
			t.Fatalf("lifeboat locked = %d, want 2", got)
		}
		if tx.Needs()["NEED-1"].Status != domain.NeedAllocated {
			t.Fatal("need should be allocated")
		}
	})
}

func TestAllocatorAtomicAllOrNothing(t *testing.T) {
	t.Parallel()
	s := setupTwoDistricts(t)
	a := New(s)
	// Request water_pump (available) and disinfectant (no stock at W1).
	need := &domain.MaterialNeed{
		ID:         "NEED-2",
		DistrictID: "D1",
		Items: []domain.NeedItem{
			{MaterialType: domain.MaterialWaterPump, Quantity: 1},
			{MaterialType: domain.MaterialDisinfectant, Quantity: 1},
		},
		UrgencyLevel: domain.UrgencyHigh,
		Status:       domain.NeedSubmitted,
		SubmittedAt:  time.Now(),
	}
	order, err := a.MatchAndLock(need)
	if err != ErrInsufficientInventory {
		t.Fatalf("expected ErrInsufficientInventory, got %v", err)
	}
	if order != nil {
		t.Fatal("expected nil order on failure")
	}
	s.View(func(tx *store.Txn) {
		if got := tx.Inventory()["W1:water_pump"].Locked; got != 0 {
			t.Fatalf("water_pump locked = %d, want 0 (rolled back)", got)
		}
		if tx.Needs()["NEED-2"].Status != domain.NeedPending {
			t.Fatal("need should be pending")
		}
	})
}

func TestAllocatorConcurrentExclusiveLock(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.Mutate(func(tx *store.Txn) {
		tx.Districts()["D1"] = &domain.District{ID: "D1"}
		tx.Districts()["D2"] = &domain.District{ID: "D2"}
		// Only 10 water pumps shared by both districts via one warehouse.
		tx.Warehouses()["W1"] = &domain.Warehouse{ID: "W1", DistrictIDs: []string{"D1", "D2"}}
		tx.Inventory()["W1:water_pump"] = &domain.InventoryItem{WarehouseID: "W1", MaterialType: domain.MaterialWaterPump, Total: 10}
	})
	a := New(s)
	// 20 concurrent needs of 1 pump each across two districts: at most 10 can lock.
	var wg sync.WaitGroup
	var allocated int64
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			need := &domain.MaterialNeed{
				ID:           fmt.Sprintf("NEED-%d", i),
				DistrictID:   "D1",
				Items:        []domain.NeedItem{{MaterialType: domain.MaterialWaterPump, Quantity: 1}},
				UrgencyLevel: domain.UrgencyHigh,
				Status:       domain.NeedSubmitted,
				SubmittedAt:  time.Now(),
			}
			if order, err := a.MatchAndLock(need); err == nil && order != nil {
				atomic.AddInt64(&allocated, 1)
			}
		}(i)
	}
	wg.Wait()
	if allocated != 10 {
		t.Fatalf("expected exactly 10 successful allocations, got %d", allocated)
	}
	s.View(func(tx *store.Txn) {
		if got := tx.Inventory()["W1:water_pump"].Locked; got != 10 {
			t.Fatalf("locked = %d, want 10 (no over-issuance)", got)
		}
	})
}

func TestAllocatorInsufficientInventory(t *testing.T) {
	t.Parallel()
	s := setupTwoDistricts(t)
	a := New(s)
	need := &domain.MaterialNeed{
		ID:           "NEED-3",
		DistrictID:   "D1",
		Items:        []domain.NeedItem{{MaterialType: domain.MaterialWaterPump, Quantity: 100}},
		UrgencyLevel: domain.UrgencyCritical,
		Status:       domain.NeedSubmitted,
		SubmittedAt:  time.Now(),
	}
	if _, err := a.MatchAndLock(need); err != ErrInsufficientInventory {
		t.Fatalf("expected ErrInsufficientInventory, got %v", err)
	}
	if err := ValidateNeed(need); err != nil {
		t.Fatalf("valid need rejected: %v", err)
	}
	bad := &domain.MaterialNeed{ID: "x", DistrictID: "D1", Items: nil}
	if err := ValidateNeed(bad); err != ErrEmptyNeed {
		t.Fatalf("expected ErrEmptyNeed, got %v", err)
	}
}

func TestAllocatorRollbackRestoresAvailability(t *testing.T) {
	t.Parallel()
	s := setupTwoDistricts(t)
	a := New(s)
	need := &domain.MaterialNeed{
		ID:           "NEED-4",
		DistrictID:   "D1",
		Items:        []domain.NeedItem{{MaterialType: domain.MaterialWaterPump, Quantity: 4}},
		UrgencyLevel: domain.UrgencyHigh,
		Status:       domain.NeedSubmitted,
		SubmittedAt:  time.Now(),
	}
	order, err := a.MatchAndLock(need)
	if err != nil {
		t.Fatalf("MatchAndLock: %v", err)
	}
	if err := a.RollbackLocks(order.ID); err != nil {
		t.Fatalf("RollbackLocks: %v", err)
	}
	s.View(func(tx *store.Txn) {
		inv := tx.Inventory()["W1:water_pump"]
		if inv.Locked != 0 {
			t.Fatalf("locked = %d, want 0 after rollback", inv.Locked)
		}
		if inv.Available() != 10 {
			t.Fatalf("available = %d, want 10 after rollback", inv.Available())
		}
		if tx.Orders()[order.ID].Status != domain.AllocationFailed {
			t.Fatal("order should be failed after rollback")
		}
	})
}

func TestAllocatorProcessPendingByUrgency(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	s.Mutate(func(tx *store.Txn) {
		tx.Districts()["D1"] = &domain.District{ID: "D1"}
		tx.Warehouses()["W1"] = &domain.Warehouse{ID: "W1", DistrictIDs: []string{"D1"}}
		// Only 5 pumps available: enough for the critical need (5) but not
		// both critical and low.
		tx.Inventory()["W1:water_pump"] = &domain.InventoryItem{WarehouseID: "W1", MaterialType: domain.MaterialWaterPump, Total: 5}
	})
	a := New(s)
	low := &domain.MaterialNeed{
		ID: "NEED-LOW", DistrictID: "D1",
		Items:        []domain.NeedItem{{MaterialType: domain.MaterialWaterPump, Quantity: 5}},
		UrgencyLevel: domain.UrgencyLow, Status: domain.NeedSubmitted,
		SubmittedAt: time.Now().Add(-time.Minute),
	}
	crit := &domain.MaterialNeed{
		ID: "NEED-CRIT", DistrictID: "D1",
		Items:        []domain.NeedItem{{MaterialType: domain.MaterialWaterPump, Quantity: 5}},
		UrgencyLevel: domain.UrgencyCritical, Status: domain.NeedSubmitted,
		SubmittedAt: time.Now(),
	}
	// Pre-seed both as pending.
	s.Mutate(func(tx *store.Txn) {
		low.Status = domain.NeedPending
		crit.Status = domain.NeedPending
		tx.Needs()[low.ID] = low
		tx.Needs()[crit.ID] = crit
	})
	created := a.ProcessPending()
	if len(created) != 1 {
		t.Fatalf("expected 1 allocation, got %d", len(created))
	}
	s.View(func(tx *store.Txn) {
		if tx.Needs()["NEED-CRIT"].Status != domain.NeedAllocated {
			t.Fatal("critical need should be allocated first by urgency priority")
		}
		if tx.Needs()["NEED-LOW"].Status != domain.NeedPending {
			t.Fatal("low need should remain pending")
		}
	})
}

func TestAllocatorCrossDistrictMatch(t *testing.T) {
	t.Parallel()
	s := setupTwoDistricts(t)
	a := New(s)
	// D2 request: W2 has pumps. A D1 cross-district match should also find W2.
	need := &domain.MaterialNeed{
		ID:           "NEED-X",
		DistrictID:   "D1",
		Items:        []domain.NeedItem{{MaterialType: domain.MaterialWaterPump, Quantity: 1}},
		UrgencyLevel: domain.UrgencyHigh,
		Status:       domain.NeedSubmitted,
		SubmittedAt:  time.Now(),
	}
	// Exhaust W1 serving D1 so serving-warehouse match fails.
	s.Mutate(func(tx *store.Txn) {
		tx.Inventory()["W1:water_pump"].Locked = 10
	})
	if _, err := a.MatchAndLock(need); err != ErrInsufficientInventory {
		t.Fatalf("serving-only match should fail when W1 exhausted, got %v", err)
	}
	// City-level cross-district match should find W2.
	order, err := a.MatchCrossDistrict(need)
	if err != nil {
		t.Fatalf("MatchCrossDistrict: %v", err)
	}
	if order.WarehouseID != "W2" {
		t.Fatalf("expected cross-district W2, got %s", order.WarehouseID)
	}
}
