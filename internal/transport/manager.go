// Package transport manages the lifecycle of transport tasks that carry
// allocation orders from warehouses to districts. A transport team may only
// update the status of tasks assigned to it; on delivery the reserved
// inventory locks are fulfilled (permanently consumed), and on failure the
// locks are rolled back so the remaining need can be re-allocated to another
// team.
package transport

import (
	"errors"
	"time"

	"flooddispatch/internal/allocation"
	"flooddispatch/internal/domain"
	"flooddispatch/internal/store"
)

var (
	// ErrTaskNotFound is returned when a transport task does not exist.
	ErrTaskNotFound = errors.New("transport task not found")
	// ErrNotAssignedTeam is returned when a team attempts to update a task it
	// is not assigned to.
	ErrNotAssignedTeam = errors.New("team is not assigned to this transport task")
	// ErrInvalidTransition is returned for an illegal status transition.
	ErrInvalidTransition = errors.New("invalid transport status transition")
	// ErrInvalidAllocationState is returned when an allocation is not in a
	// state that allows confirmation.
	ErrInvalidAllocationState = errors.New("allocation not ready for confirmation")
	// ErrAllocationNotFound is returned when an allocation order is missing.
	ErrAllocationNotFound = errors.New("allocation not found")
	// ErrTeamNotFound is returned when a transport team is unknown.
	ErrTeamNotFound = errors.New("transport team not found")
)

// UpdateOutcome describes the result of a status update, including whether
// failure triggered a need for re-allocation.
type UpdateOutcome struct {
	Task           *domain.TransportTask
	ReassignNeedID string // non-empty when a failure requires re-allocation
	ExcludeTeamID  string // team that should not be re-used
}

// Manager handles transport task lifecycle and inventory lock side effects.
type Manager struct {
	store       *store.Store
	allocator   *allocation.Allocator
	taskTimeout time.Duration
	now         func() time.Time
}

// New creates a transport Manager. now can be nil (defaults to time.Now) and
// is overridable in tests for deterministic timeout behaviour.
func New(s *store.Store, a *allocation.Allocator, taskTimeout time.Duration, now func() time.Time) *Manager {
	if now == nil {
		now = time.Now
	}
	return &Manager{store: s, allocator: a, taskTimeout: taskTimeout, now: now}
}

// ConfirmAllocation confirms a warehouse allocation and creates a transport
// task assigned to the given team. The allocation order moves to Confirmed.
func (m *Manager) ConfirmAllocation(orderID, teamID string) (*domain.TransportTask, error) {
	var task *domain.TransportTask
	var err error
	m.store.Mutate(func(tx *store.Txn) {
		if _, ok := tx.TransportTeams()[teamID]; !ok {
			err = ErrTeamNotFound
			return
		}
		order := tx.Orders()[orderID]
		if order == nil {
			err = ErrAllocationNotFound
			return
		}
		if !order.Status.CanTransitionTo(domain.AllocationConfirmed) {
			err = ErrInvalidAllocationState
			return
		}
		now := m.now()
		order.Status = domain.AllocationConfirmed
		order.ConfirmedAt = &now
		task = &domain.TransportTask{
			ID:           domain.NewID("TKT"),
			AllocationID: orderID,
			TeamID:       teamID,
			WarehouseID:  order.WarehouseID,
			DistrictID:   order.DistrictID,
			Items:        append([]domain.NeedItem(nil), order.Items...),
			Status:       domain.TransportAssigned,
			CreatedAt:    now,
			UpdatedAt:    now,
		}
		tx.TransportTasks()[task.ID] = task
		order.TransportTaskID = task.ID
	})
	return task, err
}

// UpdateStatus transitions a transport task. Only the assigned team may
// update it. Re-applying the current status is an idempotent no-op.
func (m *Manager) UpdateStatus(taskID, teamID string, target domain.TransportStatus, reason string) (UpdateOutcome, error) {
	outcome := UpdateOutcome{}
	var err error
	m.store.Mutate(func(tx *store.Txn) {
		task := tx.TransportTasks()[taskID]
		if task == nil {
			err = ErrTaskNotFound
			return
		}
		if task.TeamID != teamID {
			err = ErrNotAssignedTeam
			return
		}
		// Idempotent: applying the current status again is a no-op success.
		if task.Status == target {
			outcome.Task = task
			return
		}
		if !task.Status.CanTransitionTo(target) {
			err = ErrInvalidTransition
			return
		}
		now := m.now()
		task.Status = target
		task.UpdatedAt = now
		if target == domain.TransportFailed {
			task.FailureReason = reason
			task.ReassignCount++
		}
		outcome.Task = task
		order := tx.Orders()[task.AllocationID]
		switch target {
		case domain.TransportLoading:
			if order != nil && order.Status.CanTransitionTo(domain.AllocationShipped) {
				order.Status = domain.AllocationShipped
			}
			m.setNeedStatus(tx, order, domain.NeedShipped)
		case domain.TransportInTransit:
			// already shipped; nothing else to do
		case domain.TransportDelivered:
			if order != nil {
				if order.Status.CanTransitionTo(domain.AllocationDelivered) {
					order.Status = domain.AllocationDelivered
				}
				allocation.FulfillLocksTxn(tx, order)
			}
			m.setNeedStatus(tx, order, domain.NeedDelivered, now)
		case domain.TransportFailed:
			if order != nil {
				allocation.ReleaseLocksTxn(tx, order)
				if order.Status.CanTransitionTo(domain.AllocationFailed) {
					order.Status = domain.AllocationFailed
				}
				need := tx.Needs()[order.NeedID]
				if need != nil {
					if need.Status.CanTransitionTo(domain.NeedReassigned) {
						need.Status = domain.NeedReassigned
					}
					outcome.ReassignNeedID = need.ID
					outcome.ExcludeTeamID = task.TeamID
				}
			}
		}
	})
	return outcome, err
}

func (m *Manager) setNeedStatus(tx *store.Txn, order *domain.AllocationOrder, target domain.NeedStatus, ts ...time.Time) {
	if order == nil {
		return
	}
	need := tx.Needs()[order.NeedID]
	if need == nil {
		return
	}
	if need.Status.CanTransitionTo(target) {
		need.Status = target
	}
	if target == domain.NeedDelivered && len(ts) > 0 {
		t := ts[0]
		need.FulfilledAt = &t
	}
}

// ReassignableTasks returns transport tasks that have exceeded the configured
// timeout while still in an in-flight state, which the app may fail and
// re-allocate.
func (m *Manager) ReassignableTasks() []*domain.TransportTask {
	var stale []*domain.TransportTask
	cutoff := m.now().Add(-m.taskTimeout)
	m.store.View(func(tx *store.Txn) {
		for _, t := range tx.TransportTasks() {
			switch t.Status {
			case domain.TransportAssigned, domain.TransportLoading, domain.TransportInTransit:
				if t.UpdatedAt.Before(cutoff) {
					stale = append(stale, t)
				}
			}
		}
	})
	return stale
}

// PickDifferentTeam returns a transport team ID different from exclude,
// preferring the given order. It returns "" if none is available.
func PickDifferentTeam(tx *store.Txn, exclude string) string {
	for _, t := range tx.TransportTeams() {
		if t.ID != exclude {
			return t.ID
		}
	}
	return ""
}
