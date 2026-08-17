package transport

import (
	"testing"
	"time"

	"flooddispatch/internal/allocation"
	"flooddispatch/internal/domain"
	"flooddispatch/internal/store"
)

func setupTransportStore(t *testing.T) (*store.Store, *allocation.Allocator) {
	t.Helper()
	s, err := store.New("")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	s.Mutate(func(tx *store.Txn) {
		tx.Districts()["D1"] = &domain.District{ID: "D1"}
		tx.Warehouses()["W1"] = &domain.Warehouse{ID: "W1", DistrictIDs: []string{"D1"}}
		tx.Inventory()["W1:water_pump"] = &domain.InventoryItem{WarehouseID: "W1", MaterialType: domain.MaterialWaterPump, Total: 10}
		tx.TransportTeams()["T1"] = &domain.TransportTeam{ID: "T1"}
		tx.TransportTeams()["T2"] = &domain.TransportTeam{ID: "T2"}
	})
	a := allocation.New(s)
	return s, a
}

// submitAndAllocate creates a need, matches it, and returns the order ID.
func submitAndAllocate(t *testing.T, a *allocation.Allocator, needID string) string {
	t.Helper()
	need := &domain.MaterialNeed{
		ID: needID, DistrictID: "D1",
		Items:        []domain.NeedItem{{MaterialType: domain.MaterialWaterPump, Quantity: 3}},
		UrgencyLevel: domain.UrgencyHigh, Status: domain.NeedSubmitted, SubmittedAt: time.Now(),
	}
	order, err := a.MatchAndLock(need)
	if err != nil {
		t.Fatalf("MatchAndLock: %v", err)
	}
	return order.ID
}

func TestConfirmAllocationCreatesTask(t *testing.T) {
	t.Parallel()
	s, a := setupTransportStore(t)
	m := New(s, a, time.Minute, nil)
	orderID := submitAndAllocate(t, a, "NEED-1")
	task, err := m.ConfirmAllocation(orderID, "T1")
	if err != nil {
		t.Fatalf("ConfirmAllocation: %v", err)
	}
	if task.TeamID != "T1" || task.Status != domain.TransportAssigned {
		t.Fatalf("unexpected task: %+v", task)
	}
	s.View(func(tx *store.Txn) {
		if tx.Orders()[orderID].Status != domain.AllocationConfirmed {
			t.Fatal("order should be confirmed")
		}
	})
	// Confirming an already-confirmed order fails (invalid state).
	if _, err := m.ConfirmAllocation(orderID, "T1"); err != ErrInvalidAllocationState {
		t.Fatalf("expected ErrInvalidAllocationState, got %v", err)
	}
	// Unknown team rejected.
	orderID2 := submitAndAllocate(t, a, "NEED-1b")
	if _, err := m.ConfirmAllocation(orderID2, "NOPE"); err != ErrTeamNotFound {
		t.Fatalf("expected ErrTeamNotFound, got %v", err)
	}
}

func TestUpdateStatusOnlyAssignedTeam(t *testing.T) {
	t.Parallel()
	s, a := setupTransportStore(t)
	m := New(s, a, time.Minute, nil)
	orderID := submitAndAllocate(t, a, "NEED-2")
	task, _ := m.ConfirmAllocation(orderID, "T1")
	// T2 is not the assigned team.
	if _, err := m.UpdateStatus(task.ID, "T2", domain.TransportLoading, ""); err != ErrNotAssignedTeam {
		t.Fatalf("expected ErrNotAssignedTeam, got %v", err)
	}
	// Unknown task.
	if _, err := m.UpdateStatus("nope", "T1", domain.TransportLoading, ""); err != ErrTaskNotFound {
		t.Fatalf("expected ErrTaskNotFound, got %v", err)
	}
}

func TestDeliveredFulfillsLocks(t *testing.T) {
	t.Parallel()
	s, a := setupTransportStore(t)
	m := New(s, a, time.Minute, nil)
	orderID := submitAndAllocate(t, a, "NEED-3")
	task, _ := m.ConfirmAllocation(orderID, "T1")
	steps := []domain.TransportStatus{domain.TransportLoading, domain.TransportInTransit, domain.TransportDelivered}
	for _, st := range steps {
		if _, err := m.UpdateStatus(task.ID, "T1", st, ""); err != nil {
			t.Fatalf("UpdateStatus(%s): %v", st, err)
		}
	}
	s.View(func(tx *store.Txn) {
		inv := tx.Inventory()["W1:water_pump"]
		// 3 fulfilled: total 10->7, locked 3->0.
		if inv.Total != 7 {
			t.Fatalf("total = %d, want 7", inv.Total)
		}
		if inv.Locked != 0 {
			t.Fatalf("locked = %d, want 0", inv.Locked)
		}
		if tx.Orders()[orderID].Status != domain.AllocationDelivered {
			t.Fatal("order should be delivered")
		}
		if tx.Needs()["NEED-3"].Status != domain.NeedDelivered {
			t.Fatal("need should be delivered")
		}
	})
}

func TestFailureRollsBackAndSignalsReassign(t *testing.T) {
	t.Parallel()
	s, a := setupTransportStore(t)
	m := New(s, a, time.Minute, nil)
	orderID := submitAndAllocate(t, a, "NEED-4")
	task, _ := m.ConfirmAllocation(orderID, "T1")
	if _, err := m.UpdateStatus(task.ID, "T1", domain.TransportLoading, ""); err != nil {
		t.Fatalf("loading: %v", err)
	}
	outcome, err := m.UpdateStatus(task.ID, "T1", domain.TransportFailed, "road_blocked")
	if err != nil {
		t.Fatalf("failed: %v", err)
	}
	if outcome.ReassignNeedID != "NEED-4" || outcome.ExcludeTeamID != "T1" {
		t.Fatalf("unexpected reassign outcome: %+v", outcome)
	}
	s.View(func(tx *store.Txn) {
		inv := tx.Inventory()["W1:water_pump"]
		if inv.Locked != 0 {
			t.Fatalf("locked = %d, want 0 after rollback", inv.Locked)
		}
		if inv.Total != 10 {
			t.Fatalf("total = %d, want 10 (not consumed on failure)", inv.Total)
		}
		if tx.Orders()[orderID].Status != domain.AllocationFailed {
			t.Fatal("order should be failed")
		}
		if tx.Needs()["NEED-4"].Status != domain.NeedReassigned {
			t.Fatal("need should be reassigned")
		}
	})
}

func TestIdempotentAndInvalidTransitions(t *testing.T) {
	t.Parallel()
	s, a := setupTransportStore(t)
	m := New(s, a, time.Minute, nil)
	orderID := submitAndAllocate(t, a, "NEED-5")
	task, _ := m.ConfirmAllocation(orderID, "T1")
	// Idempotent: re-applying "loading" after already loading is a no-op.
	if _, err := m.UpdateStatus(task.ID, "T1", domain.TransportLoading, ""); err != nil {
		t.Fatalf("first loading: %v", err)
	}
	if _, err := m.UpdateStatus(task.ID, "T1", domain.TransportLoading, ""); err != nil {
		t.Fatalf("idempotent loading: %v", err)
	}
	// loading -> delivered is invalid (must pass in_transit).
	if _, err := m.UpdateStatus(task.ID, "T1", domain.TransportDelivered, ""); err != ErrInvalidTransition {
		t.Fatalf("expected ErrInvalidTransition for loading->delivered, got %v", err)
	}
}

func TestReassignableTasksTimeout(t *testing.T) {
	t.Parallel()
	s, a := setupTransportStore(t)
	base := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	now := base
	m := New(s, a, time.Hour, func() time.Time { return now })
	orderID := submitAndAllocate(t, a, "NEED-6")
	task, _ := m.ConfirmAllocation(orderID, "T1")
	if _, err := m.UpdateStatus(task.ID, "T1", domain.TransportLoading, ""); err != nil {
		t.Fatalf("loading: %v", err)
	}
	if _, err := m.UpdateStatus(task.ID, "T1", domain.TransportInTransit, ""); err != nil {
		t.Fatalf("in_transit: %v", err)
	}
	// Not stale yet.
	if len(m.ReassignableTasks()) != 0 {
		t.Fatal("task should not be stale yet")
	}
	// Advance time past timeout.
	now = base.Add(2 * time.Hour)
	stale := m.ReassignableTasks()
	if len(stale) != 1 {
		t.Fatalf("expected 1 stale task, got %d", len(stale))
	}
	// PickDifferentTeam should skip T1.
	var other string
	s.View(func(tx *store.Txn) { other = PickDifferentTeam(tx, "T1") })
	if other != "T2" {
		t.Fatalf("expected T2, got %q", other)
	}
}
