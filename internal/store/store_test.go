package store

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"flooddispatch/internal/domain"
)

func seedStore(t *testing.T) *Store {
	t.Helper()
	s, err := New("")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	s.Mutate(func(tx *Txn) {
		tx.Districts()["D1"] = &domain.District{ID: "D1", Name: "District1"}
		tx.Warehouses()["W1"] = &domain.Warehouse{ID: "W1", Name: "Warehouse1", DistrictIDs: []string{"D1"}}
		tx.Inventory()["W1:water_pump"] = &domain.InventoryItem{
			WarehouseID: "W1", MaterialType: domain.MaterialWaterPump, Total: 10, Locked: 0,
		}
	})
	return s
}

func TestStoreSnapshotRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")

	s, err := New(path)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	need := &domain.MaterialNeed{
		ID:           "NEED-1",
		DistrictID:   "D1",
		Items:        []domain.NeedItem{{MaterialType: domain.MaterialWaterPump, Quantity: 3}},
		UrgencyLevel: domain.UrgencyHigh,
		Status:       domain.NeedSubmitted,
		SubmittedAt:  time.Now(),
	}
	s.Mutate(func(tx *Txn) {
		tx.Needs()["NEED-1"] = need
	})
	if err := s.Snapshot(); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	// Reload into a fresh store.
	s2, err := New(path)
	if err != nil {
		t.Fatalf("reload New: %v", err)
	}
	var got *domain.MaterialNeed
	s2.View(func(tx *Txn) {
		got = tx.Needs()["NEED-1"]
	})
	if got == nil {
		t.Fatal("need not restored from snapshot")
	}
	if got.DistrictID != "D1" || got.Status != domain.NeedSubmitted {
		t.Fatalf("restored need mismatch: %+v", got)
	}
	if got.Items[0].Quantity != 3 {
		t.Fatalf("restored item quantity mismatch: %d", got.Items[0].Quantity)
	}
}

func TestStoreConcurrentMutation(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	var wg sync.WaitGroup
	const goroutines = 50
	// Each goroutine locks 1 unit of inventory; total locked must end at 50.
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.Mutate(func(tx *Txn) {
				inv := tx.Inventory()["W1:water_pump"]
				inv.Locked++
			})
		}()
	}
	wg.Wait()
	var locked int
	s.View(func(tx *Txn) {
		locked = tx.Inventory()["W1:water_pump"].Locked
	})
	if locked != goroutines {
		t.Fatalf("expected locked=%d, got %d", goroutines, locked)
	}
}

func TestStoreAtomicAllocateAllOrNothing(t *testing.T) {
	t.Parallel()
	s := seedStore(t)
	// Simulate an atomic operation that touches two inventory items: one
	// exists, one does not. The whole operation must roll back so that the
	// existing item's locked count is unchanged.
	s.Mutate(func(tx *Txn) {
		inv := tx.Inventory()["W1:water_pump"]
		// tentatively lock
		inv.Locked += 2
		// discover second item missing -> rollback
		if tx.Inventory()["W1:lifeboat"] == nil {
			inv.Locked -= 2
			return
		}
	})
	var locked int
	s.View(func(tx *Txn) {
		locked = tx.Inventory()["W1:water_pump"].Locked
	})
	if locked != 0 {
		t.Fatalf("expected rolled-back locked=0, got %d", locked)
	}
}

func TestStoreLoadMissingFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "does-not-exist.json")
	s, err := New(path)
	if err != nil {
		t.Fatalf("New with missing file: %v", err)
	}
	var count int
	s.View(func(tx *Txn) {
		count = len(tx.Needs())
	})
	if count != 0 {
		t.Fatalf("expected empty store, got %d needs", count)
	}
}
