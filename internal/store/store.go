// Package store provides an in-memory, snapshot-backed persistence layer with
// an atomic transaction API used by the allocation, transport and epidemic
// packages. A single RWMutex serializes all mutations so that multi-entity
// operations (such as atomic inventory matching and locking) remain
// consistent under concurrent access.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"flooddispatch/internal/domain"
)

// snapshotData holds the complete application state. It is serialized as a
// whole to provide point-in-time durability.
type snapshotData struct {
	Districts         map[string]*domain.District         `json:"districts"`
	Warehouses        map[string]*domain.Warehouse        `json:"warehouses"`
	TransportTeams    map[string]*domain.TransportTeam    `json:"transport_teams"`
	DisinfectionTeams map[string]*domain.DisinfectionTeam `json:"disinfection_teams"`
	Needs             map[string]*domain.MaterialNeed     `json:"needs"`
	Inventory         map[string]*domain.InventoryItem    `json:"inventory"`
	Locks             map[string]*domain.InventoryLock    `json:"locks"`
	Orders            map[string]*domain.AllocationOrder  `json:"orders"`
	TransportTasks    map[string]*domain.TransportTask    `json:"transport_tasks"`
	DisinfectionTasks map[string]*domain.DisinfectionTask `json:"disinfection_tasks"`
	FloodZones        map[string]*domain.FloodZone        `json:"flood_zones"`
}

func newSnapshotData() snapshotData {
	return snapshotData{
		Districts:         make(map[string]*domain.District),
		Warehouses:        make(map[string]*domain.Warehouse),
		TransportTeams:    make(map[string]*domain.TransportTeam),
		DisinfectionTeams: make(map[string]*domain.DisinfectionTeam),
		Needs:             make(map[string]*domain.MaterialNeed),
		Inventory:         make(map[string]*domain.InventoryItem),
		Locks:             make(map[string]*domain.InventoryLock),
		Orders:            make(map[string]*domain.AllocationOrder),
		TransportTasks:    make(map[string]*domain.TransportTask),
		DisinfectionTasks: make(map[string]*domain.DisinfectionTask),
		FloodZones:        make(map[string]*domain.FloodZone),
	}
}

// Txn is a handle to the store data while a lock is held. It exposes the
// underlying maps so callers can perform arbitrary atomic multi-entity
// operations. All access must happen while the enclosing Mutate/View lock
// is held.
type Txn struct {
	data *snapshotData
}

func (tx *Txn) Districts() map[string]*domain.District {
	return tx.data.Districts
}
func (tx *Txn) Warehouses() map[string]*domain.Warehouse {
	return tx.data.Warehouses
}
func (tx *Txn) TransportTeams() map[string]*domain.TransportTeam {
	return tx.data.TransportTeams
}
func (tx *Txn) DisinfectionTeams() map[string]*domain.DisinfectionTeam {
	return tx.data.DisinfectionTeams
}
func (tx *Txn) Needs() map[string]*domain.MaterialNeed {
	return tx.data.Needs
}
func (tx *Txn) Inventory() map[string]*domain.InventoryItem {
	return tx.data.Inventory
}
func (tx *Txn) Locks() map[string]*domain.InventoryLock {
	return tx.data.Locks
}
func (tx *Txn) Orders() map[string]*domain.AllocationOrder {
	return tx.data.Orders
}
func (tx *Txn) TransportTasks() map[string]*domain.TransportTask {
	return tx.data.TransportTasks
}
func (tx *Txn) DisinfectionTasks() map[string]*domain.DisinfectionTask {
	return tx.data.DisinfectionTasks
}
func (tx *Txn) FloodZones() map[string]*domain.FloodZone {
	return tx.data.FloodZones
}

// Store is the persistence and concurrency boundary for the service.
type Store struct {
	mu       sync.RWMutex
	data     snapshotData
	filePath string
}

// New creates an empty store. If filePath is non-empty and loadable, the
// stored state is loaded into memory.
func New(filePath string) (*Store, error) {
	s := &Store{
		data:     newSnapshotData(),
		filePath: filePath,
	}
	if err := s.Load(); err != nil {
		return nil, err
	}
	return s, nil
}

// Mutate runs fn while holding the write lock. All map reads and writes
// performed inside fn are atomic with respect to other goroutines.
func (s *Store) Mutate(fn func(*Txn)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&Txn{data: &s.data})
}

// View runs fn while holding the read lock.
func (s *Store) View(fn func(*Txn)) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	fn(&Txn{data: &s.data})
}

// Reset clears all in-memory state (used by tests and re-seeding).
func (s *Store) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = newSnapshotData()
}

// FilePath returns the configured persistence path (possibly empty).
func (s *Store) FilePath() string { return s.filePath }

// Snapshot serializes the current state to the configured file atomically.
// It is safe to call concurrently; a snapshot may be taken while the read
// lock is held so the marshalled data is consistent.
func (s *Store) Snapshot() error {
	if s.filePath == "" {
		return nil
	}
	s.mu.RLock()
	buf, err := json.MarshalIndent(s.data, "", "  ")
	s.mu.RUnlock()
	if err != nil {
		return fmt.Errorf("marshal snapshot: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(s.filePath), 0o755); err != nil {
		return fmt.Errorf("create snapshot dir: %w", err)
	}
	tmp := s.filePath + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o644); err != nil {
		return fmt.Errorf("write snapshot: %w", err)
	}
	if err := os.Rename(tmp, s.filePath); err != nil {
		return fmt.Errorf("rename snapshot: %w", err)
	}
	return nil
}

// ErrNoSnapshot is returned by Load when no snapshot file exists yet.
var ErrNoSnapshot = errors.New("no snapshot file")

// Load restores state from the configured file. A missing file is not an
// error: the store starts empty.
func (s *Store) Load() error {
	if s.filePath == "" {
		return nil
	}
	buf, err := os.ReadFile(s.filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read snapshot: %w", err)
	}
	loaded := newSnapshotData()
	if err := json.Unmarshal(buf, &loaded); err != nil {
		return fmt.Errorf("unmarshal snapshot: %w", err)
	}
	s.mu.Lock()
	s.data = loaded
	s.mu.Unlock()
	return nil
}

// SnapshotLoop periodically persists state until the store is closed. It
// returns once ctx-like stop channel is closed.
func (s *Store) SnapshotLoop(stop <-chan struct{}, interval time.Duration) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			// Best-effort final snapshot on shutdown.
			_ = s.Snapshot()
			return
		case <-ticker.C:
			_ = s.Snapshot()
		}
	}
}

// InventoryKey is the composite key for an inventory item.
func InventoryKey(warehouseID string, mt domain.MaterialType) string {
	return domain.InventoryKey(warehouseID, mt)
}
