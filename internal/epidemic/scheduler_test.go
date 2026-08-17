package epidemic

import (
	"testing"
	"time"

	"flooddispatch/internal/domain"
	"flooddispatch/internal/store"
)

func setupEpidemicStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.New("")
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	s.Mutate(func(tx *store.Txn) {
		tx.Districts()["D1"] = &domain.District{ID: "D1"}
		tx.DisinfectionTeams()["H1"] = &domain.DisinfectionTeam{ID: "H1"}
		tx.DisinfectionTeams()["H2"] = &domain.DisinfectionTeam{ID: "H2"}
		tx.FloodZones()["Z1"] = &domain.FloodZone{
			ID: "Z1", DistrictID: "D1", Name: "Z1",
			WaterLevel: 1.0, ThresholdLevel: 1.5, PopulationDensity: 5000,
		}
		tx.FloodZones()["Z2"] = &domain.FloodZone{
			ID: "Z2", DistrictID: "D1", Name: "Z2",
			WaterLevel: 3.0, ThresholdLevel: 1.5, PopulationDensity: 5000, // not receded
		}
	})
	return s
}

func TestComputePriority(t *testing.T) {
	t.Parallel()
	dense := &domain.FloodZone{WaterLevel: 1.0, ThresholdLevel: 1.5, PopulationDensity: 5000}
	sparse := &domain.FloodZone{WaterLevel: 1.0, ThresholdLevel: 1.5, PopulationDensity: 500}
	if ComputePriority(dense) <= ComputePriority(sparse) {
		t.Fatal("denser zone should have higher priority")
	}
	shallow := &domain.FloodZone{WaterLevel: 1.4, ThresholdLevel: 1.5, PopulationDensity: 5000}
	if ComputePriority(dense) <= ComputePriority(shallow) {
		t.Fatal("deeper recession should have higher priority")
	}
	notReceded := &domain.FloodZone{WaterLevel: 2.0, ThresholdLevel: 1.5, PopulationDensity: 99999}
	if ComputePriority(notReceded) != 99999 {
		t.Fatalf("non-receded depth should be 0; got %d", ComputePriority(notReceded))
	}
}

func TestTickDispatchOnRecede(t *testing.T) {
	t.Parallel()
	s := setupEpidemicStore(t)
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	sc := New(s, 0, 30*time.Minute, func() time.Time { return now })
	sc.Tick()
	var surface, water int
	var assigned int
	s.View(func(tx *store.Txn) {
		for _, dt := range tx.DisinfectionTasks() {
			if dt.ZoneID == "Z1" {
				switch dt.Type {
				case domain.DisinfectSurface:
					surface++
				case domain.DisinfectDrinkingWater:
					water++
				}
				if dt.AssignedTeam != "" {
					assigned++
				}
			}
		}
		// non-receded Z2 should have no tasks
		for _, dt := range tx.DisinfectionTasks() {
			if dt.ZoneID == "Z2" {
				t.Fatal("non-receded zone should not get tasks")
			}
		}
		if tx.FloodZones()["Z1"].RecededAt == nil {
			t.Fatal("RecededAt should be set")
		}
	})
	if surface != 1 || water != 1 {
		t.Fatalf("expected 1 surface + 1 water task for Z1, got surface=%d water=%d", surface, water)
	}
	if assigned != 2 {
		t.Fatalf("expected 2 assigned tasks, got %d", assigned)
	}
}

func TestTickIdempotentDispatch(t *testing.T) {
	t.Parallel()
	s := setupEpidemicStore(t)
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	sc := New(s, 0, 30*time.Minute, func() time.Time { return now })
	sc.Tick()
	sc.Tick() // should not create duplicate tasks
	var count int
	s.View(func(tx *store.Txn) {
		for _, dt := range tx.DisinfectionTasks() {
			if dt.ZoneID == "Z1" {
				count++
			}
		}
	})
	if count != 2 {
		t.Fatalf("expected 2 tasks after double tick, got %d", count)
	}
}

func TestTimeoutReassign(t *testing.T) {
	t.Parallel()
	s := setupEpidemicStore(t)
	start := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	now := start
	sc := New(s, 0, 30*time.Minute, func() time.Time { return now })
	sc.Tick()
	var taskID, firstTeam string
	s.View(func(tx *store.Txn) {
		for _, dt := range tx.DisinfectionTasks() {
			if dt.ZoneID == "Z1" && dt.Type == domain.DisinfectSurface {
				taskID = dt.ID
				firstTeam = dt.AssignedTeam
			}
		}
	})
	if taskID == "" {
		t.Fatal("no surface task found")
	}
	// Advance well past the deadline.
	now = start.Add(time.Hour)
	sc.Tick()
	s.View(func(tx *store.Txn) {
		dt := tx.DisinfectionTasks()[taskID]
		if dt.Reassigned < 1 {
			t.Fatal("task should have been reassigned at least once")
		}
		if dt.AssignedTeam == firstTeam {
			t.Fatal("task should be reassigned to a different team")
		}
		if dt.Status != domain.DisinfectionAssigned {
			t.Fatalf("task should be reassigned (assigned), got %s", dt.Status)
		}
	})
}

func TestMarkInProgressAndDone(t *testing.T) {
	t.Parallel()
	s := setupEpidemicStore(t)
	now := time.Date(2026, 8, 17, 12, 0, 0, 0, time.UTC)
	sc := New(s, 0, 30*time.Minute, func() time.Time { return now })
	sc.Tick()
	var taskID, team string
	s.View(func(tx *store.Txn) {
		for _, dt := range tx.DisinfectionTasks() {
			if dt.ZoneID == "Z1" && dt.Type == domain.DisinfectSurface {
				taskID = dt.ID
				team = dt.AssignedTeam
			}
		}
	})
	if err := sc.MarkInProgress(taskID, team); err != nil {
		t.Fatalf("MarkInProgress: %v", err)
	}
	// Wrong team rejected.
	if err := sc.MarkInProgress(taskID, "WRONG"); err != ErrNotAssignedTeam {
		t.Fatalf("expected ErrNotAssignedTeam, got %v", err)
	}
	if err := sc.MarkDone(taskID, team); err != nil {
		t.Fatalf("MarkDone: %v", err)
	}
	// Done tasks are not reassigned even past deadline.
	now = now.Add(time.Hour)
	sc.Tick()
	s.View(func(tx *store.Txn) {
		dt := tx.DisinfectionTasks()[taskID]
		if dt.Status != domain.DisinfectionDone {
			t.Fatal("done task should stay done after timeout check")
		}
		if dt.Reassigned != 0 {
			t.Fatal("done task should not be reassigned")
		}
	})
}

func TestSchedulerStartStop(t *testing.T) {
	t.Parallel()
	s := setupEpidemicStore(t)
	sc := New(s, 5*time.Millisecond, 30*time.Minute, time.Now)
	sc.Start()
	// Allow a couple of ticks.
	time.Sleep(30 * time.Millisecond)
	sc.Stop()
	var count int
	s.View(func(tx *store.Txn) {
		count = len(tx.DisinfectionTasks())
	})
	if count == 0 {
		t.Fatal("background loop should have dispatched tasks")
	}
}
