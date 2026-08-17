// Package epidemic implements the background scheduler that computes
// disinfection priorities from receding water levels and population density,
// batch-dispatches surface disinfection and drinking-water disinfection tasks,
// and automatically reassigns tasks that exceed their deadline.
package epidemic

import (
	"errors"
	"sort"
	"sync"
	"time"

	"flooddispatch/internal/domain"
	"flooddispatch/internal/store"
)

var (
	// ErrDisinfectionTaskNotFound is returned when a task does not exist.
	ErrDisinfectionTaskNotFound = errors.New("disinfection task not found")
	// ErrNotAssignedTeam is returned when a team updates a task it does not own.
	ErrNotAssignedTeam = errors.New("disinfection team is not assigned to this task")
	// ErrInvalidTransition is returned for an illegal status transition.
	ErrInvalidTransition = errors.New("invalid disinfection status transition")
)

// Scheduler periodically evaluates flood zones and manages disinfection tasks.
type Scheduler struct {
	store       *store.Store
	interval    time.Duration
	taskTimeout time.Duration
	now         func() time.Time
	cursor      int // round-robin cursor for team assignment
	mu          sync.Mutex
	stop        chan struct{}
	started     bool
}

// New creates a Scheduler. interval is the background tick period (<=0
// disables the background loop; Tick may still be called directly). now may
// be nil (defaults to time.Now) for deterministic tests.
func New(s *store.Store, interval, taskTimeout time.Duration, now func() time.Time) *Scheduler {
	if now == nil {
		now = time.Now
	}
	return &Scheduler{store: s, interval: interval, taskTimeout: taskTimeout, now: now}
}

// Start launches the background tick loop. It is a no-op if the interval is
// non-positive or the scheduler is already running.
func (sc *Scheduler) Start() {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.started || sc.interval <= 0 {
		return
	}
	sc.stop = make(chan struct{})
	sc.started = true
	go sc.loop()
}

// Stop signals the background loop to exit.
func (sc *Scheduler) Stop() {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if !sc.started {
		return
	}
	close(sc.stop)
	sc.started = false
}

func (sc *Scheduler) loop() {
	ticker := time.NewTicker(sc.interval)
	defer ticker.Stop()
	for {
		select {
		case <-sc.stop:
			return
		case <-ticker.C:
			sc.Tick()
		}
	}
}

// ComputePriority ranks a receded zone: areas with higher population density
// and deeper recession (more water receded below the safe threshold) are more
// urgent for epidemic prevention.
func ComputePriority(zone *domain.FloodZone) int {
	recedeDepth := zone.ThresholdLevel - zone.WaterLevel
	if recedeDepth < 0 {
		recedeDepth = 0
	}
	return int(zone.PopulationDensity * (1 + recedeDepth))
}

// Tick runs one scheduling cycle: discovers receded zones and creates tasks,
// assigns pending tasks to teams by priority, and reassigns timed-out tasks.
func (sc *Scheduler) Tick() {
	sc.store.Mutate(func(tx *store.Txn) {
		now := sc.now()
		for _, zone := range tx.FloodZones() {
			if !zone.IsReceded() {
				continue
			}
			if zone.RecededAt == nil {
				t := now
				zone.RecededAt = &t
			}
			sc.ensureTasks(tx, zone, now)
		}
		sc.assignPending(tx, now)
		sc.reassignTimeouts(tx, now)
	})
}

// ensureTasks creates one surface-disinfection and one drinking-water-
// disinfection task per receded zone, unless an active (non-done) task of
// that type already exists for the zone.
func (sc *Scheduler) ensureTasks(tx *store.Txn, zone *domain.FloodZone, now time.Time) {
	hasSurface, hasWater := false, false
	for _, t := range tx.DisinfectionTasks() {
		if t.ZoneID != zone.ID || t.Status == domain.DisinfectionDone {
			continue
		}
		switch t.Type {
		case domain.DisinfectSurface:
			hasSurface = true
		case domain.DisinfectDrinkingWater:
			hasWater = true
		}
	}
	priority := ComputePriority(zone)
	if !hasSurface {
		sc.createTask(tx, zone, domain.DisinfectSurface, priority, now)
	}
	if !hasWater {
		sc.createTask(tx, zone, domain.DisinfectDrinkingWater, priority, now)
	}
}

func (sc *Scheduler) createTask(tx *store.Txn, zone *domain.FloodZone, typ domain.DisinfectionTaskType, priority int, now time.Time) {
	id := domain.NewID("DT")
	tx.DisinfectionTasks()[id] = &domain.DisinfectionTask{
		ID:         id,
		ZoneID:     zone.ID,
		DistrictID: zone.DistrictID,
		Type:       typ,
		Priority:   priority,
		Status:     domain.DisinfectionPending,
		CreatedAt:  now,
		Deadline:   now.Add(sc.taskTimeout),
	}
}

// assignPending assigns pending tasks to disinfection teams round-robin,
// highest priority first, refreshing the deadline on assignment.
func (sc *Scheduler) assignPending(tx *store.Txn, now time.Time) {
	teams := sortedTeams(tx)
	if len(teams) == 0 {
		return
	}
	var pending []*domain.DisinfectionTask
	for _, t := range tx.DisinfectionTasks() {
		if t.Status == domain.DisinfectionPending {
			pending = append(pending, t)
		}
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].Priority > pending[j].Priority })
	for i, t := range pending {
		team := teams[(sc.cursor+i)%len(teams)]
		t.AssignedTeam = team
		t.Status = domain.DisinfectionAssigned
		t.Deadline = now.Add(sc.taskTimeout)
	}
	sc.cursor += len(pending)
}

// reassignTimeouts moves tasks whose deadline has passed to a different team
// with a refreshed deadline, incrementing their reassignment counter.
func (sc *Scheduler) reassignTimeouts(tx *store.Txn, now time.Time) {
	teams := sortedTeams(tx)
	for _, t := range tx.DisinfectionTasks() {
		if t.Status == domain.DisinfectionDone || !now.After(t.Deadline) {
			continue
		}
		prev := t.AssignedTeam
		if t.Status.CanTransitionTo(domain.DisinfectionTimeout) {
			t.Status = domain.DisinfectionTimeout
		}
		if t.Status.CanTransitionTo(domain.DisinfectionPending) {
			t.Status = domain.DisinfectionPending
		}
		t.AssignedTeam = pickDifferentTeam(teams, prev)
		if t.AssignedTeam != "" && t.Status.CanTransitionTo(domain.DisinfectionAssigned) {
			t.Status = domain.DisinfectionAssigned
		}
		t.Deadline = now.Add(sc.taskTimeout)
		t.Reassigned++
	}
}

func pickDifferentTeam(teams []string, exclude string) string {
	if len(teams) == 0 {
		return ""
	}
	for _, id := range teams {
		if id != exclude {
			return id
		}
	}
	return teams[0]
}

func sortedTeams(tx *store.Txn) []string {
	var ids []string
	for id := range tx.DisinfectionTeams() {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// MarkInProgress moves an assigned task to in_progress. Only the assigned
// team may update it.
func (sc *Scheduler) MarkInProgress(taskID, teamID string) error {
	return sc.update(taskID, teamID, domain.DisinfectionInProgress)
}

// MarkDone completes a task. Only the assigned team may update it.
func (sc *Scheduler) MarkDone(taskID, teamID string) error {
	var err error
	sc.store.Mutate(func(tx *store.Txn) {
		t := tx.DisinfectionTasks()[taskID]
		if t == nil {
			err = ErrDisinfectionTaskNotFound
			return
		}
		if t.AssignedTeam != teamID {
			err = ErrNotAssignedTeam
			return
		}
		if !t.Status.CanTransitionTo(domain.DisinfectionDone) {
			err = ErrInvalidTransition
			return
		}
		now := sc.now()
		t.Status = domain.DisinfectionDone
		t.CompletedAt = &now
	})
	return err
}

func (sc *Scheduler) update(taskID, teamID string, target domain.DisinfectionStatus) error {
	var err error
	sc.store.Mutate(func(tx *store.Txn) {
		t := tx.DisinfectionTasks()[taskID]
		if t == nil {
			err = ErrDisinfectionTaskNotFound
			return
		}
		if t.AssignedTeam != teamID {
			err = ErrNotAssignedTeam
			return
		}
		if t.Status == target {
			return // idempotent
		}
		if !t.Status.CanTransitionTo(target) {
			err = ErrInvalidTransition
			return
		}
		t.Status = target
	})
	return err
}
