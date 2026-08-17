// Package app orchestrates the allocation, transport and epidemic subsystems
// into a coherent service: it wires the store, allocator, transport manager
// and disinfection scheduler, adds idempotent need submission, round-robin
// team assignment, automatic failure reassignment, city-level cross-district
// transfer and seed data for a fresh start.
package app

import (
	"errors"
	"sync"
	"time"

	"flooddispatch/internal/allocation"
	"flooddispatch/internal/domain"
	"flooddispatch/internal/epidemic"
	"flooddispatch/internal/store"
	"flooddispatch/internal/transport"
)

var (
	// ErrNeedNotFound is returned when a need does not exist.
	ErrNeedNotFound = errors.New("need not found")
	// ErrNoTransportTeam is returned when no transport team is available.
	ErrNoTransportTeam = errors.New("no transport team available")
	// ErrNeedNotPending is returned when a transfer targets a need that is
	// not awaiting allocation.
	ErrNeedNotPending = errors.New("need is not pending or reassigned")
)

// SubmitResult is the outcome of a need submission.
type SubmitResult struct {
	Need       *domain.MaterialNeed    `json:"need"`
	Allocation *domain.AllocationOrder `json:"allocation,omitempty"`
	Pending    bool                    `json:"pending"`
}

// TransportUpdateResult is the outcome of a transport status update.
type TransportUpdateResult struct {
	Task       *domain.TransportTask `json:"task"`
	Reassigned *domain.TransportTask `json:"reassigned,omitempty"`
}

// Config holds tunable service parameters.
type Config struct {
	ListenAddr              string
	DataFile                string
	SnapshotIntervalSeconds int
	EpidemicIntervalSeconds int
	TransportTaskTimeout    time.Duration
	DisinfectionTaskTimeout time.Duration
}

// App is the application orchestrator.
type App struct {
	store      *store.Store
	allocator  *allocation.Allocator
	transport  *transport.Manager
	scheduler  *epidemic.Scheduler
	idem       *idempotencyCache
	teamCursor int
	teamMu     sync.Mutex
}

// New builds an App from a config, loading any persisted state and seeding
// initial data on a fresh start.
func New(cfg Config) (*App, error) {
	s, err := store.New(cfg.DataFile)
	if err != nil {
		return nil, err
	}
	alloc := allocation.New(s)
	mgr := transport.New(s, alloc, cfg.TransportTaskTimeout, nil)
	sched := epidemic.New(s, time.Duration(cfg.EpidemicIntervalSeconds)*time.Second, cfg.DisinfectionTaskTimeout, nil)
	a := &App{
		store:     s,
		allocator: alloc,
		transport: mgr,
		scheduler: sched,
		idem:      newIdempotencyCache(10 * time.Minute),
	}
	if a.isEmpty() {
		a.Seed()
	}
	return a, nil
}

// Store exposes the underlying store (used by the API for queries and by the
// snapshot loop).
func (a *App) Store() *store.Store { return a.store }

// Scheduler exposes the epidemic scheduler (used to Start/Stop the background
// loop and to update disinfection task status).
func (a *App) Scheduler() *epidemic.Scheduler { return a.scheduler }

// Allocator exposes the allocator (used to reprocess pending needs).
func (a *App) Allocator() *allocation.Allocator { return a.allocator }

func (a *App) isEmpty() bool {
	var empty bool
	a.store.View(func(tx *store.Txn) {
		empty = len(tx.Districts()) == 0
	})
	return empty
}

// SubmitNeed creates a need, atomically matches and locks inventory, and
// caches the result by idempotency key so duplicate submissions do not create
// duplicate needs or allocations.
func (a *App) SubmitNeed(need *domain.MaterialNeed, idemKey string) (*SubmitResult, error) {
	if idemKey != "" {
		if needID, ok := a.idem.lookup(idemKey); ok {
			return a.currentResult(needID), nil
		}
	}
	need.ID = domain.NewID("NEED")
	need.Status = domain.NeedSubmitted
	if need.SubmittedAt.IsZero() {
		need.SubmittedAt = time.Now()
	}
	if err := allocation.ValidateNeed(need); err != nil {
		return nil, err
	}
	a.store.Mutate(func(tx *store.Txn) {
		tx.Needs()[need.ID] = need
	})
	order, err := a.allocator.MatchAndLock(need)
	res := &SubmitResult{Need: need}
	if err != nil {
		if errors.Is(err, allocation.ErrInsufficientInventory) {
			res.Pending = true
		} else {
			return nil, err
		}
	}
	if order != nil {
		res.Allocation = order
	}
	if idemKey != "" {
		a.idem.remember(idemKey, need.ID)
	}
	return res, nil
}

func (a *App) currentResult(needID string) *SubmitResult {
	var need *domain.MaterialNeed
	var order *domain.AllocationOrder
	a.store.View(func(tx *store.Txn) {
		need = tx.Needs()[needID]
		if need != nil && need.Status == domain.NeedAllocated {
			for _, o := range tx.Orders() {
				if o.NeedID == needID && o.Status != domain.AllocationFailed {
					order = o
					break
				}
			}
		}
	})
	if need == nil {
		return &SubmitResult{}
	}
	return &SubmitResult{Need: need, Allocation: order, Pending: need.Status == domain.NeedPending}
}

// ConfirmAllocation confirms a warehouse allocation and assigns a transport
// team to carry it (round-robin selection).
func (a *App) ConfirmAllocation(orderID string) (*domain.TransportTask, error) {
	teamID := a.pickTeam("")
	if teamID == "" {
		return nil, ErrNoTransportTeam
	}
	return a.transport.ConfirmAllocation(orderID, teamID)
}

// UpdateTransportStatus updates a transport task and, on failure, re-allocates
// the remaining need and assigns it to a different team.
func (a *App) UpdateTransportStatus(taskID, teamID string, status domain.TransportStatus, reason string) (*TransportUpdateResult, error) {
	outcome, err := a.transport.UpdateStatus(taskID, teamID, status, reason)
	if err != nil {
		return nil, err
	}
	res := &TransportUpdateResult{Task: outcome.Task}
	if outcome.ReassignNeedID != "" {
		if newTask, rerr := a.reassign(outcome.ReassignNeedID, outcome.ExcludeTeamID); rerr == nil && newTask != nil {
			res.Reassigned = newTask
		}
	}
	return res, nil
}

func (a *App) reassign(needID, excludeTeam string) (*domain.TransportTask, error) {
	var need *domain.MaterialNeed
	a.store.View(func(tx *store.Txn) { need = tx.Needs()[needID] })
	if need == nil {
		return nil, ErrNeedNotFound
	}
	order, err := a.allocator.MatchAndLock(need)
	if err != nil || order == nil {
		// Could not re-allocate now; the need is pending and will be retried
		// by ProcessPending on the next inventory change.
		return nil, nil
	}
	team := a.pickTeam(excludeTeam)
	if team == "" {
		team = a.pickTeam("")
	}
	if team == "" {
		return nil, ErrNoTransportTeam
	}
	return a.transport.ConfirmAllocation(order.ID, team)
}

// Transfer performs a city-level cross-district re-allocation of a pending or
// reassigned need against any warehouse (not only those serving the district).
func (a *App) Transfer(needID string) (*SubmitResult, error) {
	var need *domain.MaterialNeed
	a.store.View(func(tx *store.Txn) { need = tx.Needs()[needID] })
	if need == nil {
		return nil, ErrNeedNotFound
	}
	if need.Status != domain.NeedPending && need.Status != domain.NeedReassigned {
		return nil, ErrNeedNotPending
	}
	need.TransferFrom = need.DistrictID
	order, err := a.allocator.MatchCrossDistrict(need)
	if err != nil {
		return nil, err
	}
	return &SubmitResult{Need: need, Allocation: order}, nil
}

// pickTeam returns the next transport team ID (round-robin), excluding the
// given team if possible. Returns "" if no team is available.
func (a *App) pickTeam(exclude string) string {
	a.teamMu.Lock()
	defer a.teamMu.Unlock()
	var ids []string
	a.store.View(func(tx *store.Txn) {
		for id := range tx.TransportTeams() {
			ids = append(ids, id)
		}
	})
	if len(ids) == 0 {
		return ""
	}
	// Stable order for determinism.
	for i := 0; i < len(ids); i++ {
		idx := (a.teamCursor + i) % len(ids)
		if ids[idx] != exclude || len(ids) == 1 {
			a.teamCursor = (idx + 1) % len(ids)
			return ids[idx]
		}
	}
	return ids[0]
}

// idempotencyCache maps an idempotency key to a need ID with TTL eviction.
type idempotencyCache struct {
	mu      sync.Mutex
	entries map[string]idemEntry
	ttl     time.Duration
}

type idemEntry struct {
	needID    string
	expiresAt time.Time
}

func newIdempotencyCache(ttl time.Duration) *idempotencyCache {
	c := &idempotencyCache{entries: make(map[string]idemEntry), ttl: ttl}
	go c.gc()
	return c
}

func (c *idempotencyCache) gc() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		c.mu.Lock()
		now := time.Now()
		for k, e := range c.entries {
			if now.After(e.expiresAt) {
				delete(c.entries, k)
			}
		}
		c.mu.Unlock()
	}
}

func (c *idempotencyCache) remember(key, needID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = idemEntry{needID: needID, expiresAt: time.Now().Add(c.ttl)}
}

func (c *idempotencyCache) lookup(key string) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || time.Now().After(e.expiresAt) {
		return "", false
	}
	return e.needID, true
}

// Seed populates initial reference data when the store is empty.
func (a *App) Seed() {
	a.store.Mutate(func(tx *store.Txn) {
		tx.Districts()["D1"] = &domain.District{ID: "D1", Name: "海淀"}
		tx.Districts()["D2"] = &domain.District{ID: "D2", Name: "朝阳"}
		tx.Districts()["D3"] = &domain.District{ID: "D3", Name: "大兴"}
		tx.Warehouses()["W1"] = &domain.Warehouse{ID: "W1", Name: "中心储备库", DistrictIDs: []string{"D1", "D2"}}
		tx.Warehouses()["W2"] = &domain.Warehouse{ID: "W2", Name: "南部储备库", DistrictIDs: []string{"D3"}}
		tx.Inventory()["W1:water_pump"] = &domain.InventoryItem{WarehouseID: "W1", MaterialType: domain.MaterialWaterPump, Total: 200}
		tx.Inventory()["W1:lifeboat"] = &domain.InventoryItem{WarehouseID: "W1", MaterialType: domain.MaterialLifeboat, Total: 50}
		tx.Inventory()["W1:disinfectant"] = &domain.InventoryItem{WarehouseID: "W1", MaterialType: domain.MaterialDisinfectant, Total: 2000}
		tx.Inventory()["W2:water_pump"] = &domain.InventoryItem{WarehouseID: "W2", MaterialType: domain.MaterialWaterPump, Total: 150}
		tx.Inventory()["W2:lifeboat"] = &domain.InventoryItem{WarehouseID: "W2", MaterialType: domain.MaterialLifeboat, Total: 30}
		tx.Inventory()["W2:disinfectant"] = &domain.InventoryItem{WarehouseID: "W2", MaterialType: domain.MaterialDisinfectant, Total: 1500}
		tx.TransportTeams()["T1"] = &domain.TransportTeam{ID: "T1", Name: "运输一队", HomeBase: "W1"}
		tx.TransportTeams()["T2"] = &domain.TransportTeam{ID: "T2", Name: "运输二队", HomeBase: "W1"}
		tx.TransportTeams()["T3"] = &domain.TransportTeam{ID: "T3", Name: "运输三队", HomeBase: "W2"}
		tx.DisinfectionTeams()["H1"] = &domain.DisinfectionTeam{ID: "H1", Name: "消杀一队"}
		tx.DisinfectionTeams()["H2"] = &domain.DisinfectionTeam{ID: "H2", Name: "消杀二队"}
		tx.FloodZones()["Z1"] = &domain.FloodZone{ID: "Z1", DistrictID: "D1", Name: "Z1", WaterLevel: 0.8, ThresholdLevel: 1.5, PopulationDensity: 8000}
		tx.FloodZones()["Z2"] = &domain.FloodZone{ID: "Z2", DistrictID: "D2", Name: "Z2", WaterLevel: 2.0, ThresholdLevel: 1.5, PopulationDensity: 6000}
		tx.FloodZones()["Z3"] = &domain.FloodZone{ID: "Z3", DistrictID: "D3", Name: "Z3", WaterLevel: 1.2, ThresholdLevel: 1.5, PopulationDensity: 4000}
	})
}
