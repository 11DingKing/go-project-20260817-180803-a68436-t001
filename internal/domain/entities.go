// Package domain defines the core domain entities for the flood-season
// emergency allocation and post-disaster disinfection scheduling service.
package domain

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"
)

// MaterialType identifies a kind of emergency relief material.
type MaterialType string

const (
	MaterialWaterPump    MaterialType = "water_pump"   // 抽水泵
	MaterialLifeboat     MaterialType = "lifeboat"     // 救生艇
	MaterialDisinfectant MaterialType = "disinfectant" // 消毒药剂
)

// AllMaterialTypes returns every supported material type.
func AllMaterialTypes() []MaterialType {
	return []MaterialType{MaterialWaterPump, MaterialLifeboat, MaterialDisinfectant}
}

// UrgencyLevel ranks how urgent a material need is. Higher is more urgent.
type UrgencyLevel int

const (
	UrgencyLow UrgencyLevel = iota
	UrgencyMedium
	UrgencyHigh
	UrgencyCritical
)

// String returns the textual representation of an urgency level.
func (u UrgencyLevel) String() string {
	switch u {
	case UrgencyLow:
		return "low"
	case UrgencyMedium:
		return "medium"
	case UrgencyHigh:
		return "high"
	case UrgencyCritical:
		return "critical"
	default:
		return "unknown"
	}
}

// ParseUrgency parses a textual urgency level.
func ParseUrgency(s string) (UrgencyLevel, bool) {
	switch s {
	case "low":
		return UrgencyLow, true
	case "medium":
		return UrgencyMedium, true
	case "high":
		return UrgencyHigh, true
	case "critical":
		return UrgencyCritical, true
	default:
		return 0, false
	}
}

// Role identifies an organizational level for hierarchical visibility.
type Role string

const (
	RoleCityHQ        Role = "city_hq"        // 市级防汛指挥部
	RoleDistrictHQ    Role = "district_hq"    // 区县防汛指挥部
	RoleWarehouse     Role = "warehouse"      // 储备库
	RoleTransportTeam Role = "transport_team" // 运输队
	RoleHealthDept    Role = "health_dept"    // 卫生防疫部门
)

// District is a 区县 in the command hierarchy.
type District struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Warehouse is a 储备库 that holds inventory and serves a set of districts.
type Warehouse struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	DistrictIDs []string `json:"district_ids"`
}

// TransportTeam is a 运输队 that carries allocation orders.
type TransportTeam struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	HomeBase string `json:"home_base"`
}

// DisinfectionTeam is a 防疫消杀队 that executes disinfection tasks.
type DisinfectionTeam struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// NeedItem is one line item of a material need (material type + quantity).
type NeedItem struct {
	MaterialType MaterialType `json:"material_type"`
	Quantity     int          `json:"quantity"`
}

// MaterialNeed is a demand submitted by a district flood control HQ.
type MaterialNeed struct {
	ID           string       `json:"id"`
	DistrictID   string       `json:"district_id"`
	Items        []NeedItem   `json:"items"`
	UrgencyLevel UrgencyLevel `json:"urgency_level"`
	Status       NeedStatus   `json:"status"`
	SubmittedAt  time.Time    `json:"submitted_at"`
	FulfilledAt  *time.Time   `json:"fulfilled_at,omitempty"`
	TransferFrom string       `json:"transfer_from,omitempty"` // set by city-level cross-district transfer
}

// InventoryItem tracks stock at a warehouse for one material type.
type InventoryItem struct {
	WarehouseID  string       `json:"warehouse_id"`
	MaterialType MaterialType `json:"material_type"`
	Total        int          `json:"total"`  // total stock
	Locked       int          `json:"locked"` // reserved by active locks
}

// Available returns the unreserved stock.
func (i InventoryItem) Available() int {
	avail := i.Total - i.Locked
	if avail < 0 {
		return 0
	}
	return avail
}

// InventoryLock is an exclusive reservation of warehouse stock for an
// allocation order. While active, the reserved quantity cannot be consumed
// by any other allocation, which prevents over-issuance.
type InventoryLock struct {
	ID           string       `json:"id"`
	WarehouseID  string       `json:"warehouse_id"`
	MaterialType MaterialType `json:"material_type"`
	Quantity     int          `json:"quantity"`
	AllocationID string       `json:"allocation_id"`
	NeedID       string       `json:"need_id"`
	Status       LockStatus   `json:"status"`
	CreatedAt    time.Time    `json:"created_at"`
}

// AllocationOrder is an allocation ticket flowing from a matched need to a
// warehouse for confirmation and shipment.
type AllocationOrder struct {
	ID              string           `json:"id"`
	NeedID          string           `json:"need_id"`
	DistrictID      string           `json:"district_id"`
	WarehouseID     string           `json:"warehouse_id"`
	Items           []NeedItem       `json:"items"`
	LockIDs         []string         `json:"lock_ids"`
	Status          AllocationStatus `json:"status"`
	CreatedAt       time.Time        `json:"created_at"`
	ConfirmedAt     *time.Time       `json:"confirmed_at,omitempty"`
	TransportTaskID string           `json:"transport_task_id,omitempty"`
}

// TransportTask carries an allocation order from a warehouse to a district.
type TransportTask struct {
	ID            string          `json:"id"`
	AllocationID  string          `json:"allocation_id"`
	TeamID        string          `json:"team_id"`
	WarehouseID   string          `json:"warehouse_id"`
	DistrictID    string          `json:"district_id"`
	Items         []NeedItem      `json:"items"`
	Status        TransportStatus `json:"status"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
	FailureReason string          `json:"failure_reason,omitempty"`
	ReassignCount int             `json:"reassign_count"`
}

// FloodZone is a monitored area used by the epidemic scheduler.
type FloodZone struct {
	ID                string     `json:"id"`
	DistrictID        string     `json:"district_id"`
	Name              string     `json:"name"`
	WaterLevel        float64    `json:"water_level"`        // current water level (m)
	ThresholdLevel    float64    `json:"threshold_level"`    // at or below => receded
	PopulationDensity float64    `json:"population_density"` // people per km²
	RecededAt         *time.Time `json:"receded_at,omitempty"`
}

// IsReceded reports whether the water has receded below the safe threshold.
func (z FloodZone) IsReceded() bool {
	return z.WaterLevel <= z.ThresholdLevel
}

// DisinfectionTaskType distinguishes surface disinfection from drinking-water
// disinfection tasks.
type DisinfectionTaskType string

const (
	DisinfectSurface       DisinfectionTaskType = "surface_disinfection"        // 消杀
	DisinfectDrinkingWater DisinfectionTaskType = "drinking_water_disinfection" // 饮用水消毒
)

// DisinfectionTask is a unit of post-flood epidemic prevention work.
type DisinfectionTask struct {
	ID           string               `json:"id"`
	ZoneID       string               `json:"zone_id"`
	DistrictID   string               `json:"district_id"`
	Type         DisinfectionTaskType `json:"type"`
	Priority     int                  `json:"priority"`
	Status       DisinfectionStatus   `json:"status"`
	AssignedTeam string               `json:"assigned_team,omitempty"`
	CreatedAt    time.Time            `json:"created_at"`
	Deadline     time.Time            `json:"deadline"`
	CompletedAt  *time.Time           `json:"completed_at,omitempty"`
	Reassigned   int                  `json:"reassigned"`
}

// NewID generates a prefixed unique identifier using cryptographic randomness.
// It has no shared mutable state and is safe to call concurrently.
func NewID(prefix string) string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// Fallback that still provides uniqueness within a single process.
		return fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano())
	}
	return fmt.Sprintf("%s-%s", prefix, hex.EncodeToString(b))
}

// InventoryKey is the composite key for an inventory item in the store.
func InventoryKey(warehouseID string, mt MaterialType) string {
	return warehouseID + ":" + string(mt)
}
